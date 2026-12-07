// Package pq holds the node's post-quantum PSK delivery: an age hybrid
// identity (ML-KEM-768 + X25519) that clients seal WireGuard preshared keys to,
// the Ed25519 signature that binds its recipient to this node, and the checks
// that open a sealed PSK. It contains no cryptography of its own: age does the
// sealing and libp2p's Ed25519 key does the signing.
package pq

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"filippo.io/age"
)

// Settings keys. The identities are secret and never leave node_settings.
const (
	keyIdentity        = "pq_age_identity"
	keyIdentityCreated = "pq_age_identity_created_at"
	keyPrevious        = "pq_age_identity_prev"
	keyPreviousUntil   = "pq_age_identity_prev_until"
)

const (
	// RotateEvery is how long one identity stays current.
	RotateEvery = 7 * 24 * time.Hour
	// Grace is how long the previous identity still opens PSKs sealed to it.
	Grace = 24 * time.Hour
)

// Settings is the node_settings subset the keyring needs.
type Settings interface {
	GetSetting(ctx context.Context, key string) (string, error)
	SetSettings(ctx context.Context, values map[string]string) error
	DeleteSettings(ctx context.Context, keys ...string) error
}

// Keyring is the node's current age hybrid identity plus, for Grace after a
// rotation, the one before it.
type Keyring struct {
	st  Settings
	now func() time.Time

	mu            sync.RWMutex
	current       *age.HybridIdentity
	created       time.Time
	previous      *age.HybridIdentity
	previousUntil time.Time
}

// Load reads the keyring from settings, creating the first identity when none
// exists. A previous identity past its grace period is deleted.
func Load(ctx context.Context, st Settings) (*Keyring, error) {
	return load(ctx, st, time.Now)
}

func load(ctx context.Context, st Settings, now func() time.Time) (*Keyring, error) {
	k := &Keyring{st: st, now: now}
	enc, err := st.GetSetting(ctx, keyIdentity)
	if err != nil {
		return nil, err
	}
	if enc == "" {
		id, err := age.GenerateHybridIdentity()
		if err != nil {
			return nil, err
		}
		created := now()
		if err := st.SetSettings(ctx, map[string]string{
			keyIdentity:        id.String(),
			keyIdentityCreated: formatUnix(created),
		}); err != nil {
			return nil, err
		}
		k.current, k.created = id, created
		return k, nil
	}
	if k.current, err = age.ParseHybridIdentity(enc); err != nil {
		return nil, errors.New("stored PQ identity is unreadable")
	}
	createdRaw, err := st.GetSetting(ctx, keyIdentityCreated)
	if err != nil {
		return nil, err
	}
	if k.created, err = parseUnix(createdRaw); err != nil {
		// Without a creation time, count from now rather than rotate at once.
		k.created = now()
		if err := st.SetSettings(ctx, map[string]string{keyIdentityCreated: formatUnix(k.created)}); err != nil {
			return nil, err
		}
	}
	prev, err := st.GetSetting(ctx, keyPrevious)
	if err != nil {
		return nil, err
	}
	if prev != "" {
		untilRaw, err := st.GetSetting(ctx, keyPreviousUntil)
		if err != nil {
			return nil, err
		}
		until, uerr := parseUnix(untilRaw)
		id, perr := age.ParseHybridIdentity(prev)
		if uerr == nil && perr == nil && now().Before(until) {
			k.previous, k.previousUntil = id, until
		} else if err := st.DeleteSettings(ctx, keyPrevious, keyPreviousUntil); err != nil {
			return nil, err
		}
	}
	return k, nil
}

// Recipient is the current public recipient, "age1pq1...".
func (k *Keyring) Recipient() string {
	k.mu.RLock()
	defer k.mu.RUnlock()
	return k.current.Recipient().String()
}

// A sealed PSK must be addressed only to this node. age normally accepts a
// file when any of its recipient stanzas can be opened by an identity.
type soleRecipient struct{ *age.HybridIdentity }

func (id soleRecipient) Unwrap(stanzas []*age.Stanza) ([]byte, error) {
	if len(stanzas) != 1 {
		return nil, ErrSealedRecipient
	}
	return id.HybridIdentity.Unwrap(stanzas)
}

// identities returns the identities that may open a sealed PSK right now.
func (k *Keyring) identities() []age.Identity {
	k.mu.RLock()
	defer k.mu.RUnlock()
	ids := []age.Identity{soleRecipient{k.current}}
	if k.previous != nil && k.now().Before(k.previousUntil) {
		ids = append(ids, soleRecipient{k.previous})
	}
	return ids
}

// Maintain deletes a previous identity whose grace has ended and rotates the
// current one when it is RotateEvery old. It reports whether it rotated, which
// means the recipient changed and the gateway needs a fresh hello.
func (k *Keyring) Maintain(ctx context.Context) (bool, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	if k.previous != nil && !now.Before(k.previousUntil) {
		if err := k.st.DeleteSettings(ctx, keyPrevious, keyPreviousUntil); err != nil {
			return false, err
		}
		k.previous, k.previousUntil = nil, time.Time{}
	}
	if now.Sub(k.created) < RotateEvery {
		return false, nil
	}
	next, err := age.GenerateHybridIdentity()
	if err != nil {
		return false, err
	}
	until := now.Add(Grace)
	if err := k.st.SetSettings(ctx, map[string]string{
		keyIdentity:        next.String(),
		keyIdentityCreated: formatUnix(now),
		keyPrevious:        k.current.String(),
		keyPreviousUntil:   formatUnix(until),
	}); err != nil {
		return false, err
	}
	k.previous, k.previousUntil = k.current, until
	k.current, k.created = next, now
	return true, nil
}

// Run calls Maintain every interval until ctx ends, and onRotate after each
// rotation so the node can send the new recipient in a fresh hello.
func (k *Keyring) Run(ctx context.Context, interval time.Duration, onRotate func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		rotated, err := k.Maintain(ctx)
		if err != nil {
			slog.Warn("PQ identity maintenance failed", "err", err)
		} else if rotated {
			slog.Info("PQ identity rotated", "grace", Grace.String())
			if onRotate != nil {
				onRotate()
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func formatUnix(t time.Time) string { return strconv.FormatInt(t.Unix(), 10) }

func parseUnix(s string) (time.Time, error) {
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil || n <= 0 {
		return time.Time{}, fmt.Errorf("invalid unix time %q", s)
	}
	return time.Unix(n, 0), nil
}
