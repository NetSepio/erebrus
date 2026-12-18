package gatewayclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/NetSepio/erebrus/internal/netcidr"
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

	minBackoff = time.Second
	maxBackoff = 60 * time.Second
	// commandQueueSize bounds commands waiting for the worker. A full queue
	// answers the command at once rather than stalling the read loop.
	commandQueueSize = 32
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
	onHelloAck       func(HelloAck)
	onProbeResult    func(ProbeResult)
	// peerForward is the last authoritative_access_mode, kept for callers
	// of PeerForwarding. The hello_ack handler is what applies it; a
	// missing value denies same-tunnel forwarding.
	peerForward    netcidr.PeerForwarding
	peerForwardSet bool
	refreshToken   func(context.Context) (string, error)
	connected      atomic.Bool
	// acked is set when the current session receives hello_ack; Run then
	// starts the next reconnect from the shortest backoff.
	acked    atomic.Bool
	commands chan Command // the current session's command queue, under mu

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

// SetHelloAckHandler receives every hello_ack, including the v2.1 observed
// address and location (I4).
func (c *Client) SetHelloAckHandler(fn func(HelloAck)) { c.onHelloAck = fn }

// PeerForwarding returns the last authoritative_access_mode. Before any
// hello_ack, and when the object is missing, the reason is "missing".
func (c *Client) PeerForwarding() netcidr.PeerForwarding {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.peerForwardSet {
		return netcidr.PeerForwarding{Reason: "missing"}
	}
	return c.peerForward
}

// SetProbeResultHandler receives the gateway's traffic-probe results (I5).
func (c *Client) SetProbeResultHandler(fn func(ProbeResult)) { c.onProbeResult = fn }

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
//
// Reconnects back off from one second up to a minute and start from one
// second again after a session that reached hello_ack. The node token is
// refreshed only when the gateway answers the dial with 401, and Run still
// waits before the next dial, so a gateway that fails the WebSocket upgrade
// for another reason cannot drive a dial/refresh loop.
func (c *Client) Run(ctx context.Context) {
	backoff := minBackoff
	for {
		if ctx.Err() != nil {
			return
		}
		c.acked.Store(false)
		err := c.session(ctx)
		if ctx.Err() != nil {
			return
		}
		if c.acked.Load() {
			backoff = minBackoff
		}
		if c.refreshToken != nil && isAuthDialError(err) {
			if tok, rerr := c.refreshToken(ctx); rerr == nil && tok != "" {
				c.mu.Lock()
				c.nodeToken = tok
				c.mu.Unlock()
				c.log.Info("gateway node token refreshed")
			} else if rerr != nil {
				c.log.Warn("gateway token refresh failed", "err", rerr)
			}
		}
		c.log.Warn("gateway disconnected", "err", err, "retry_in", backoff)
		if !sleepCtx(ctx, jittered(backoff)) {
			return
		}
		backoff = min(2*backoff, maxBackoff)
	}
}

// jittered spreads reconnects by -10%..+10% so a gateway restart is not met
// by every node at the same instant.
func jittered(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	return d - d/10 + time.Duration(rand.Int63n(int64(d/5)+1))
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// DialError is a failed WebSocket upgrade. Status is the gateway's HTTP
// status, 0 when no response arrived.
type DialError struct {
	Status int
	Err    error
}

func (e *DialError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("ws dial: HTTP %d: %v", e.Status, e.Err)
	}
	return fmt.Sprintf("ws dial: %v", e.Err)
}

func (e *DialError) Unwrap() error { return e.Err }

// isAuthDialError reports whether the gateway refused the node token: an
// HTTP 401 on the upgrade. Other failed upgrades (502, 503, 429) are not
// token problems.
func isAuthDialError(err error) bool {
	var de *DialError
	return errors.As(err, &de) && de.Status == http.StatusUnauthorized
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
	ws, resp, err := dialer.DialContext(ctx, wsURL, header)
	if err != nil {
		de := &DialError{Err: err}
		if resp != nil {
			de.Status = resp.StatusCode
			_ = resp.Body.Close()
		}
		return de
	}
	defer ws.Close()

	c.log.Info("gateway connected", "url", wsURL)
	c.connected.Store(true)
	defer c.connected.Store(false)

	// Commands run one at a time on a worker, in arrival order, so a slow
	// one (sync_firewall) neither blocks the read loop past pongWait nor
	// reorders against the next.
	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	queue := make(chan Command, commandQueueSize)
	c.mu.Lock()
	c.commands = queue
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.commands = nil
		c.mu.Unlock()
	}()
	go c.commandWorker(ctx, sessCtx, ws, queue)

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

// commandWorker runs queued commands until the session ends. Commands run
// under the client's context, not the session's: one that has started is not
// cut off half way when the connection drops.
func (c *Client) commandWorker(ctx, sessCtx context.Context, ws *websocket.Conn, queue <-chan Command) {
	for {
		select {
		case <-sessCtx.Done():
			return
		case cmd := <-queue:
			if err := c.runCommand(ctx, ws, cmd); err != nil {
				c.log.Warn("gateway command result not delivered", "action", cmd.Action, "err", err)
			}
		}
	}
}

func (c *Client) runCommand(ctx context.Context, ws *websocket.Conn, cmd Command) error {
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
}

func (c *Client) enqueueCommand(ws *websocket.Conn, cmd Command) error {
	c.mu.Lock()
	queue := c.commands
	c.mu.Unlock()
	if queue != nil {
		select {
		case queue <- cmd:
			return nil
		default:
		}
	}
	frame, err := wrap(TypeCommandResult, CommandResult{RequestID: cmd.RequestID, Error: "node busy: command queue full"})
	if err != nil {
		return err
	}
	return c.writeMessage(ws, websocket.TextMessage, frame)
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
		c.mu.Lock()
		c.peerForward = ack.PeerForwarding()
		c.peerForwardSet = true
		if ack.HeartbeatIntervalSec > 0 {
			c.heartbeatSec = ack.HeartbeatIntervalSec
		}
		c.mu.Unlock()
		if ack.HeartbeatIntervalSec > 0 {
			interval := time.Duration(ack.HeartbeatIntervalSec) * time.Second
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
		c.acked.Store(true)
		if c.onHelloAck != nil {
			c.onHelloAck(ack)
		}
		if c.onReconnect != nil {
			c.onReconnect()
		}
	case TypeProbeResult:
		var res ProbeResult
		if err := json.Unmarshal(env.Data, &res); err != nil {
			return err
		}
		if c.onProbeResult != nil {
			c.onProbeResult(res)
		}
	case TypeCommand:
		var cmd Command
		if err := json.Unmarshal(env.Data, &cmd); err != nil {
			return err
		}
		return c.enqueueCommand(ws, cmd)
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
