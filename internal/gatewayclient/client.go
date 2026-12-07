package gatewayclient

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const (
	defaultHeartbeatSec = 30
	usageInterval       = 60 * time.Second
	// Shorter than the gateway's 300s uptime bucket so each one is attested.
	registryInterval = 30 * time.Second
	writeWait        = 10 * time.Second
	pongWait         = 95 * time.Second
	pingPeriod       = 27 * time.Second
)

// SnapshotProvider supplies protocol payloads the gateway expects.
type SnapshotProvider interface {
	BuildHello(nodeID string) Hello
	BuildHeartbeat(status string) Heartbeat
	BuildUsageReport() UsageReport
}

// CommandHandler executes gateway control commands.
type CommandHandler interface {
	HandleCommand(ctx context.Context, cmd Command) CommandResult
}

// Client maintains the node→gateway WebSocket control plane.
type Client struct {
	gatewayURL string
	nodeToken  string
	nodeID     string
	log        *slog.Logger

	snap   SnapshotProvider
	cmds   CommandHandler
	status func() string

	mu               sync.Mutex
	writeMu          sync.Mutex
	helloMu          sync.Mutex
	heartbeatSec     int
	heartbeatUpdates chan time.Duration
	helloRequests    chan struct{}
	onReconnect      func()
	refreshToken     func(context.Context) (string, error)
	connected        atomic.Bool

	// Optional on-chain registry participation; nil keeps the node out of it.
	attester      Attester
	registryNonce string
	uptimeBucket  int64
}

// New constructs a gateway WebSocket client.
func New(gatewayURL, nodeID, nodeToken string, snap SnapshotProvider, cmds CommandHandler, status func() string) *Client {
	return &Client{
		gatewayURL:       strings.TrimRight(gatewayURL, "/"),
		nodeID:           nodeID,
		nodeToken:        nodeToken,
		snap:             snap,
		cmds:             cmds,
		status:           status,
		heartbeatSec:     defaultHeartbeatSec,
		heartbeatUpdates: make(chan time.Duration, 1),
		helloRequests:    make(chan struct{}, 1),
		log:              slog.Default(),
	}
}

// SetLogger overrides the default logger.
func (c *Client) SetLogger(log *slog.Logger) {
	if log != nil {
		c.log = log
	}
}

// SetOnReconnect is called after each successful reconnect (e.g. to re-send hello).
func (c *Client) SetOnReconnect(fn func()) { c.onReconnect = fn }

// SetTokenRefresher is called when the WS dial fails with an auth error so the
// client can obtain a fresh control-plane PASETO before retrying.
func (c *Client) SetTokenRefresher(fn func(context.Context) (string, error)) {
	c.refreshToken = fn
}

// RequestHello asks the client to send a fresh hello on the open connection,
// for example after the PQ recipient rotates. The gateway handles every hello
// frame, so no reconnect is needed. Without a connection, the next session's
// hello carries the change anyway.
func (c *Client) RequestHello() {
	select {
	case c.helloRequests <- struct{}{}:
	default: // one is already pending
	}
}

// Connected reports whether the gateway WebSocket session is active.
func (c *Client) Connected() bool { return c.connected.Load() }

// Run dials the gateway and maintains the connection until ctx is cancelled.
func (c *Client) Run(ctx context.Context) {
	backoff := time.Second
	for {
		if ctx.Err() != nil {
			return
		}
		err := c.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if err != nil && c.refreshToken != nil && isAuthDialError(err) {
			if tok, rerr := c.refreshToken(ctx); rerr == nil && tok != "" {
				c.mu.Lock()
				c.nodeToken = tok
				c.mu.Unlock()
				c.log.Info("gateway node token refreshed")
				backoff = time.Second
				continue
			} else if rerr != nil {
				c.log.Warn("gateway token refresh failed", "err", rerr)
			}
		}
		c.log.Warn("gateway disconnected", "err", err)
		jitter := time.Duration(rand.Int63n(int64(backoff / 5)))
		sleep := backoff + jitter - backoff/10
		select {
		case <-ctx.Done():
			return
		case <-time.After(sleep):
		}
		if backoff < 60*time.Second {
			backoff *= 2
		}
	}
}

func isAuthDialError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "bad handshake") ||
		strings.Contains(msg, "401") ||
		strings.Contains(msg, "unauthorized")
}

func (c *Client) session(ctx context.Context) error {
	wsURL := strings.Replace(c.gatewayURL, "https://", "wss://", 1)
	wsURL = strings.Replace(wsURL, "http://", "ws://", 1)
	wsURL += "/api/v2/nodes/ws"

	c.mu.Lock()
	nodeToken := c.nodeToken
	c.mu.Unlock()

	header := http.Header{}
	header.Set("Authorization", "Bearer "+nodeToken)
	dialer := websocket.Dialer{HandshakeTimeout: 10 * time.Second}
	ws, _, err := dialer.DialContext(ctx, wsURL, header)
	if err != nil {
		return fmt.Errorf("ws dial: %w", err)
	}
	defer ws.Close()

	c.log.Info("gateway connected", "url", wsURL)
	c.connected.Store(true)
	defer c.connected.Store(false)

	if err := c.sendHello(ws); err != nil {
		return err
	}
	c.resumeRegistry(ws)

	errCh := make(chan error, 2)
	go func() { errCh <- c.readPump(ctx, ws) }()
	go func() { errCh <- c.writePump(ctx, ws) }()

	select {
	case <-ctx.Done():
		_ = c.writeMessage(ws, websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
		return ctx.Err()
	case err := <-errCh:
		return err
	}
}

func (c *Client) sendHello(ws *websocket.Conn) error {
	// Build and write under one lock. A hello built before a recipient
	// rotation must not be written after the hello that carries the new one.
	c.helloMu.Lock()
	defer c.helloMu.Unlock()
	hello := c.snap.BuildHello(c.nodeID)
	frame, err := wrap(TypeHello, hello)
	if err != nil {
		return err
	}
	return c.writeMessage(ws, websocket.TextMessage, frame)
}

func (c *Client) readPump(ctx context.Context, ws *websocket.Conn) error {
	ws.SetReadLimit(1 << 20)
	_ = ws.SetReadDeadline(time.Now().Add(pongWait))
	ws.SetPongHandler(func(string) error {
		return ws.SetReadDeadline(time.Now().Add(pongWait))
	})
	for {
		_, raw, err := ws.ReadMessage()
		if err != nil {
			return err
		}
		_ = ws.SetReadDeadline(time.Now().Add(pongWait))
		if err := c.handleFrame(ctx, ws, raw); err != nil {
			c.log.Warn("handle gateway frame", "err", err)
		}
	}
}

func (c *Client) handleFrame(ctx context.Context, ws *websocket.Conn, raw []byte) error {
	var env Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return err
	}
	switch env.Type {
	case TypeHelloAck:
		var ack HelloAck
		if err := json.Unmarshal(env.Data, &ack); err != nil {
			return err
		}
		if ack.HeartbeatIntervalSec > 0 {
			interval := time.Duration(ack.HeartbeatIntervalSec) * time.Second
			c.mu.Lock()
			c.heartbeatSec = ack.HeartbeatIntervalSec
			c.mu.Unlock()
			select {
			case c.heartbeatUpdates <- interval:
			default:
				select {
				case <-c.heartbeatUpdates:
				default:
				}
				c.heartbeatUpdates <- interval
			}
		}
		if c.onReconnect != nil {
			c.onReconnect()
		}
	case TypeCommand:
		var cmd Command
		if err := json.Unmarshal(env.Data, &cmd); err != nil {
			return err
		}
		res := c.cmds.HandleCommand(ctx, cmd)
		frame, err := wrap(TypeCommandResult, res)
		if err != nil {
			return err
		}
		if err := c.writeMessage(ws, websocket.TextMessage, frame); err != nil {
			return err
		}
		// Publish the current short ID, or withdraw endpoints if the restart failed.
		if cmd.Action == ActionRotateReality {
			return c.sendHello(ws)
		}
		return nil
	case TypeRegistryChallenge:
		c.onRegistryChallenge(ws, env.Data)
	case TypeRegistryResult:
		c.onRegistryResult(env.Data)
	default:
		c.log.Debug("ignore gateway message", "type", env.Type)
	}
	return nil
}

func (c *Client) writePump(ctx context.Context, ws *websocket.Conn) error {
	c.mu.Lock()
	hbSec := c.heartbeatSec
	c.mu.Unlock()
	if hbSec <= 0 {
		hbSec = defaultHeartbeatSec
	}
	hbTicker := time.NewTicker(time.Duration(hbSec) * time.Second)
	usageTicker := time.NewTicker(usageInterval)
	pingTicker := time.NewTicker(pingPeriod)
	// Drives uptime attestations and queued-sponsorship polling; both no-op
	// when the node is not taking part in the registry.
	registryTicker := time.NewTicker(registryInterval)
	defer func() { hbTicker.Stop() }()
	defer usageTicker.Stop()
	defer pingTicker.Stop()
	defer registryTicker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case interval := <-c.heartbeatUpdates:
			if interval > 0 {
				hbTicker.Stop()
				hbTicker = time.NewTicker(interval)
			}
		case <-hbTicker.C:
			status := "online"
			if c.status != nil {
				status = c.status()
			}
			hb := c.snap.BuildHeartbeat(status)
			frame, err := wrap(TypeHeartbeat, hb)
			if err != nil {
				return err
			}
			if err := c.writeMessage(ws, websocket.TextMessage, frame); err != nil {
				return err
			}
			c.mu.Lock()
			nodeToken := c.nodeToken
			c.mu.Unlock()
			// Best-effort REST heartbeat keeps org_nodes.last_seen_at in sync when WS is up.
			go func(h Heartbeat) {
				ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
				defer cancel()
				if err := PostRESTHeartbeat(ctx, c.gatewayURL, c.nodeID, nodeToken, h); err != nil {
					c.log.Debug("rest heartbeat failed", "err", err)
				}
			}(hb)
		case <-usageTicker.C:
			ur := c.snap.BuildUsageReport()
			frame, err := wrap(TypeUsageReport, ur)
			if err != nil {
				return err
			}
			if err := c.writeMessage(ws, websocket.TextMessage, frame); err != nil {
				return err
			}
		case <-c.helloRequests:
			if err := c.sendHello(ws); err != nil {
				return err
			}
		case <-registryTicker.C:
			c.attestUptime(ws)
			c.pollRegistry(ws)
		case <-pingTicker.C:
			if err := c.writeMessage(ws, websocket.PingMessage, nil); err != nil {
				return err
			}
		}
	}
}

func (c *Client) writeMessage(ws *websocket.Conn, messageType int, data []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = ws.SetWriteDeadline(time.Now().Add(writeWait))
	return ws.WriteMessage(messageType, data)
}
