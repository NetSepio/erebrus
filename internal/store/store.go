// Package store is the node-local persistence layer, backed by SQLite
// (modernc.org/sqlite, pure Go — CGO-free). It replaces the v1 per-UUID JSON
// files and gives us atomic multi-protocol provisioning and race-free IP
// allocation.
package store

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// ErrNotFound is returned when a peer does not exist.
var ErrNotFound = errors.New("not found")

// Store wraps the SQLite database.
type Store struct {
	db *sql.DB
}

// Peer is a provisioned VPN client on this node.
type Peer struct {
	ID             string
	Name           string
	Wallet         string
	WGPublicKey    string
	WGAllowedIP    string // CIDR, e.g. 10.0.0.7/32
	WGPresharedKey string
	ProxyUUID      string
	ProxyPassword  string
	Enabled        bool
	CreatedAt      int64
	UpdatedAt      int64
	ExpiresAt      int64
	// PSKSealed is true when WGPresharedKey arrived as a sealed blob only this
	// node could open. The PSK is then never returned to a caller.
	PSKSealed bool
	WGSynced  bool // desired peer state was successfully applied to WireGuard
}

// Open opens (creating if necessary) the SQLite database at path and applies
// migrations. Busy timeout + WAL keep concurrent reads smooth.
func Open(path string) (*Store, error) {
	// secure_delete overwrites deleted content, so removed PSKs, PQ
	// identities and node tokens do not linger in free pages.
	dsn := fmt.Sprintf("file:%s?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=foreign_keys(1)&_pragma=secure_delete(1)", path)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	// SQLite is single-writer; cap connections to avoid lock churn.
	db.SetMaxOpenConns(1)
	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	// The DB holds private key material (WG server key, REALITY key, per-peer
	// PSKs). Restrict it to the owner; default SQLite creation is 0644.
	restrictPerms(path)
	return s, nil
}

// restrictPerms tightens the DB file (and its WAL/SHM sidecars) to 0600.
func restrictPerms(path string) {
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		_ = os.Chmod(p, 0o600)
	}
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

func (s *Store) migrate() error {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	for _, name := range names {
		b, err := migrationsFS.ReadFile("migrations/" + name)
		if err != nil {
			return err
		}
		if _, err := s.db.Exec(string(b)); err != nil {
			return fmt.Errorf("migration %s: %w", name, err)
		}
	}
	// The SQL files above run on every boot, so they must be idempotent and
	// cannot carry a plain ALTER TABLE ... ADD COLUMN. Added columns go here.
	if err := s.ensureColumn("peers", "psk_sealed", "INTEGER NOT NULL DEFAULT 0"); err != nil {
		return err
	}
	return s.ensureColumn("peers", "wg_synced", "INTEGER NOT NULL DEFAULT 0")
}

// ensureColumn adds a column unless the table already has it. table, column
// and decl are constants from this package, never caller input.
func (s *Store) ensureColumn(table, column, decl string) error {
	rows, err := s.db.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		if name == column {
			return nil
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if _, err := s.db.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + column + ` ` + decl); err != nil {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}

// --- node_settings ---

// GetSetting returns a setting value; ("", nil) if absent.
func (s *Store) GetSetting(ctx context.Context, key string) (string, error) {
	var v string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM node_settings WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return v, err
}

const upsertSetting = `INSERT INTO node_settings(key, value) VALUES(?, ?)
 ON CONFLICT(key) DO UPDATE SET value = excluded.value`

// SetSetting upserts a setting.
func (s *Store) SetSetting(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, upsertSetting, key, value)
	return err
}

// SetSettings persists related settings together, including a full carrier rotation.
func (s *Store) SetSettings(ctx context.Context, values map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for key, value := range values {
		if _, err := tx.ExecContext(ctx, upsertSetting, key, value); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// DeleteSettings removes settings. Missing keys are not an error.
func (s *Store) DeleteSettings(ctx context.Context, keys ...string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx, `DELETE FROM node_settings WHERE key = ?`, key); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// --- peers ---

// SetPeersSynced records the result of a full interface reconciliation. The
// WireGuard manager serializes peer mutations through the confirmation write.
func (s *Store) SetPeersSynced(ctx context.Context, synced bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE peers SET wg_synced = ? WHERE wg_synced != ?`, synced, synced)
	return err
}

// GetPeer returns a peer by id.
func (s *Store) GetPeer(ctx context.Context, id string) (*Peer, error) {
	row := s.db.QueryRowContext(ctx, selectCols+` WHERE id = ?`, id)
	p, err := scanPeer(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

// ListPeers returns all peers ordered by creation time.
func (s *Store) ListPeers(ctx context.Context) ([]*Peer, error) {
	rows, err := s.db.QueryContext(ctx, selectCols+` ORDER BY created_at ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Peer
	for rows.Next() {
		p, err := scanPeer(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeletePeer removes a peer. Idempotent: deleting a missing peer is not an error.
func (s *Store) DeletePeer(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM peers WHERE id = ?`, id)
	return err
}

// DisablePeers turns peers off without deleting them. The gateway enables a
// peer again by provisioning it.
func (s *Store) DisablePeers(ctx context.Context, ids []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `UPDATE peers SET enabled=0, wg_synced=0 WHERE id=?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// TrimPeerKeys strips whitespace that versions before 7f5d0e4 stored around
// WireGuard keys. A row whose trimmed key collides with another row is
// disabled instead. It returns the ids it changed.
func (s *Store) TrimPeerKeys(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT id, wg_public_key, wg_preshared_key FROM peers
		 WHERE enabled = 1 AND (wg_public_key != trim(wg_public_key, ' '||char(9,10,13))
		    OR wg_preshared_key != trim(wg_preshared_key, ' '||char(9,10,13)))`)
	if err != nil {
		return nil, err
	}
	type padded struct{ id, pub, psk string }
	var todo []padded
	for rows.Next() {
		var p padded
		if err := rows.Scan(&p.id, &p.pub, &p.psk); err != nil {
			rows.Close()
			return nil, err
		}
		todo = append(todo, p)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var changed []string
	for _, p := range todo {
		_, err := s.db.ExecContext(ctx,
			`UPDATE peers SET wg_public_key=?, wg_preshared_key=?, wg_synced=0 WHERE id=?`,
			strings.TrimSpace(p.pub), strings.TrimSpace(p.psk), p.id)
		if err != nil {
			// Most likely the trimmed key is already stored under another id.
			if _, derr := s.db.ExecContext(ctx, `UPDATE peers SET enabled=0, wg_synced=0 WHERE id=?`, p.id); derr != nil {
				return changed, derr
			}
		}
		changed = append(changed, p.id)
	}
	return changed, nil
}

// UpsertPeer creates or updates a peer, allocating a WireGuard IP from subnet
// on first creation. The whole operation runs in one immediate transaction so
// IP allocation is race-free even under concurrent calls. On update, the
// allocated IP and generated proxy credentials are preserved.
//
// gen supplies freshly generated values used only when creating a new peer.
func (s *Store) UpsertPeer(ctx context.Context, in *Peer, subnet string, gen GeneratedCreds) (*Peer, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback() //nolint:errcheck

	existing, err := txGetPeer(ctx, tx, in.ID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// A WireGuard key already held under another peer id moves to the id in
	// this request: the row is re-keyed in the same transaction, keeping its
	// address and proxy credentials. A later DELETE of the new id then removes
	// the tunnel, and a DELETE of the old id no longer reaches it.
	if existing == nil && in.WGPublicKey != "" {
		byKey, keyErr := txGetPeerByWGPublicKey(ctx, tx, in.WGPublicKey)
		if keyErr != nil && !errors.Is(keyErr, sql.ErrNoRows) {
			return nil, keyErr
		}
		if byKey != nil {
			if _, err := tx.ExecContext(ctx, `UPDATE peers SET id=? WHERE id=?`, in.ID, byKey.ID); err != nil {
				return nil, err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE carrier_credentials SET peer_id=? WHERE peer_id=?`, in.ID, byKey.ID); err != nil {
				return nil, err
			}
			byKey.ID = in.ID
			existing = byKey
		}
	}

	now := time.Now().Unix()
	if existing != nil {
		// Update: preserve IP and proxy credentials, refresh mutable fields.
		existing.Name = in.Name
		existing.Wallet = in.Wallet
		existing.WGPublicKey = in.WGPublicKey
		existing.WGPresharedKey = in.WGPresharedKey
		existing.PSKSealed = in.PSKSealed
		existing.WGSynced = false
		existing.Enabled = in.Enabled
		existing.ExpiresAt = in.ExpiresAt
		existing.UpdatedAt = now
		if _, err := tx.ExecContext(ctx,
			`UPDATE peers SET wg_synced=0, name=?, wallet=?, wg_public_key=?, wg_preshared_key=?, psk_sealed=?,
			 enabled=?, updated_at=?, expires_at=? WHERE id=?`,
			existing.Name, existing.Wallet, existing.WGPublicKey, existing.WGPresharedKey, boolToInt(existing.PSKSealed),
			boolToInt(existing.Enabled), existing.UpdatedAt, existing.ExpiresAt, existing.ID); err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return existing, nil
	}

	// Create: allocate the next free IP within the transaction.
	allocated, err := txAllocateIP(ctx, tx, subnet)
	if err != nil {
		return nil, err
	}
	p := &Peer{
		ID:             in.ID,
		Name:           in.Name,
		Wallet:         in.Wallet,
		WGPublicKey:    in.WGPublicKey,
		WGAllowedIP:    allocated,
		WGPresharedKey: in.WGPresharedKey,
		PSKSealed:      in.PSKSealed,
		ProxyUUID:      gen.ProxyUUID,
		ProxyPassword:  gen.ProxyPassword,
		Enabled:        in.Enabled,
		CreatedAt:      now,
		UpdatedAt:      now,
		ExpiresAt:      in.ExpiresAt,
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO peers(id,name,wallet,wg_public_key,wg_allowed_ip,wg_preshared_key,psk_sealed,
		 proxy_uuid,proxy_password,enabled,created_at,updated_at,expires_at)
		 VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		p.ID, p.Name, p.Wallet, p.WGPublicKey, p.WGAllowedIP, p.WGPresharedKey, boolToInt(p.PSKSealed),
		p.ProxyUUID, p.ProxyPassword, boolToInt(p.Enabled), p.CreatedAt, p.UpdatedAt, p.ExpiresAt); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return p, nil
}

// GeneratedCreds carries freshly minted credentials for a new peer.
type GeneratedCreds struct {
	ProxyUUID     string
	ProxyPassword string
}

const selectCols = `SELECT id,name,wallet,wg_public_key,wg_allowed_ip,wg_preshared_key,psk_sealed,
 proxy_uuid,proxy_password,enabled,created_at,updated_at,expires_at,wg_synced FROM peers`

type scanner interface {
	Scan(dest ...any) error
}

func scanPeer(sc scanner) (*Peer, error) {
	var p Peer
	var enabled, sealed int
	err := sc.Scan(&p.ID, &p.Name, &p.Wallet, &p.WGPublicKey, &p.WGAllowedIP, &p.WGPresharedKey, &sealed,
		&p.ProxyUUID, &p.ProxyPassword, &enabled, &p.CreatedAt, &p.UpdatedAt, &p.ExpiresAt, &p.WGSynced)
	if err != nil {
		return nil, err
	}
	p.Enabled = enabled != 0
	p.PSKSealed = sealed != 0
	return &p, nil
}

func txGetPeer(ctx context.Context, tx *sql.Tx, id string) (*Peer, error) {
	return scanPeer(tx.QueryRowContext(ctx, selectCols+` WHERE id = ?`, id))
}

func txGetPeerByWGPublicKey(ctx context.Context, tx *sql.Tx, wgPub string) (*Peer, error) {
	return scanPeer(tx.QueryRowContext(ctx, selectCols+` WHERE wg_public_key = ?`, wgPub))
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
