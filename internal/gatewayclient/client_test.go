package gatewayclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestHelloAckPublishesHeartbeatUpdate(t *testing.T) {
	client := New("https://gateway.example", "node", "token", nil, nil, nil)
	data, err := json.Marshal(Envelope{
		Type: TypeHelloAck,
		Data: json.RawMessage(`{"heartbeat_interval_sec":12}`),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.handleFrame(context.Background(), (*websocket.Conn)(nil), data); err != nil {
		t.Fatal(err)
	}
	select {
	case interval := <-client.heartbeatUpdates:
		if interval != 12*time.Second {
			t.Fatalf("interval interval = %s", interval)
		}
	default:
		t.Fatal("heartbeat update was not published")
	}
}

// ND-03: only a 401 on the upgrade means the token is bad.
func TestIsAuthDialError(t *testing.T) {
	for status, want := range map[int]bool{401: true, 403: false, 429: false, 502: false, 503: false, 0: false} {
		err := fmt.Errorf("session: %w", &DialError{Status: status, Err: websocket.ErrBadHandshake})
		if got := isAuthDialError(err); got != want {
			t.Errorf("status %d: auth = %v, want %v", status, got, want)
		}
	}
	if isAuthDialError(errors.New("websocket: bad handshake")) {
		t.Error("a bare bad handshake is not an auth error")
	}
}

// ND-03: a gateway whose WebSocket path fails while token refresh works must
// not be hammered: every dial is followed by a wait, refresh or not.
func TestRunWaitsBetweenDialsAndRefreshesOnlyOn401(t *testing.T) {
	var dials, refreshes atomic.Int32
	status := atomic.Int32{}
	status.Store(http.StatusServiceUnavailable)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dials.Add(1)
		w.WriteHeader(int(status.Load()))
	}))
	defer srv.Close()

	client := New(srv.URL, "node", "token", nil, nil, nil)
	client.SetTokenRefresher(func(context.Context) (string, error) {
		refreshes.Add(1)
		return "fresh", nil
	})
	ctx, cancel := context.WithTimeout(t.Context(), 2500*time.Millisecond)
	defer cancel()
	client.Run(ctx)
	// 0s, ~1s, ~3s: at most three dials fit in 2.5s with backoff.
	if n := dials.Load(); n < 2 || n > 3 {
		t.Fatalf("dials in 2.5s against a 503 = %d", n)
	}
	if refreshes.Load() != 0 {
		t.Fatal("refreshed the token on a 503")
	}

	status.Store(http.StatusUnauthorized)
	dials.Store(0)
	ctx2, cancel2 := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel2()
	client.Run(ctx2)
	if n := dials.Load(); n > 2 {
		t.Fatalf("dials in 1.5s against a 401 = %d (refresh must not skip the wait)", n)
	}
	if refreshes.Load() == 0 {
		t.Fatal("no refresh on 401")
	}
}

type slowCommands struct {
	started chan string
	release chan struct{}
}

func (s *slowCommands) HandleCommand(_ context.Context, cmd Command) CommandResult {
	s.started <- cmd.RequestID
	if cmd.RequestID == "slow" {
		<-s.release
	}
	return CommandResult{RequestID: cmd.RequestID, OK: true}
}

type staticSnap struct{}

func (staticSnap) BuildHello(string) Hello         { return Hello{NodeID: "node"} }
func (staticSnap) BuildHeartbeat(string) Heartbeat { return Heartbeat{} }
func (staticSnap) BuildUsageReport() UsageReport   { return UsageReport{} }

// ND-03: a slow command does not block the read loop; commands still run in
// order; a session's hello_ack resets the reconnect backoff.
func TestCommandsRunOnWorker(t *testing.T) {
	upgrader := websocket.Upgrader{}
	conns := make(chan *websocket.Conn, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err == nil {
			conns <- c
		}
	}))
	defer srv.Close()
	cmds := &slowCommands{started: make(chan string, 4), release: make(chan struct{})}
	client := New(srv.URL, "node", "token", staticSnap{}, cmds, nil)
	acks := make(chan HelloAck, 1)
	client.SetHelloAckHandler(func(a HelloAck) { acks <- a })
	probes := make(chan ProbeResult, 1)
	client.SetProbeResultHandler(func(p ProbeResult) { probes <- p })
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { client.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	var ws *websocket.Conn
	select {
	case ws = <-conns:
	case <-time.After(5 * time.Second):
		t.Fatal("no connection")
	}
	defer ws.Close()
	send := func(raw string) {
		t.Helper()
		if err := ws.WriteMessage(websocket.TextMessage, []byte(raw)); err != nil {
			t.Fatal(err)
		}
	}
	send(`{"type":"command","data":{"request_id":"slow","action":"sync_firewall"}}`)
	send(`{"type":"command","data":{"request_id":"next","action":"drain"}}`)
	send(canonicalProbeResult)
	send(canonicalHelloAckV21)

	// The read loop kept going while "slow" runs.
	select {
	case p := <-probes:
		if p.Error != ProbeNoEgress {
			t.Fatalf("probe = %+v", p)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("probe_result not delivered while a command was running")
	}
	select {
	case a := <-acks:
		if a.ObservedIP != "203.0.113.5" {
			t.Fatalf("ack = %+v", a)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("hello_ack not delivered while a command was running")
	}
	if !client.acked.Load() {
		t.Fatal("hello_ack did not mark the session")
	}
	if got := <-cmds.started; got != "slow" {
		t.Fatalf("first command = %s", got)
	}
	select {
	case got := <-cmds.started:
		t.Fatalf("%s started before slow finished", got)
	case <-time.After(100 * time.Millisecond):
	}
	close(cmds.release)
	if got := <-cmds.started; got != "next" {
		t.Fatalf("second command = %s", got)
	}
}

func TestJitterStaysWithinTenPercent(t *testing.T) {
	for i := 0; i < 200; i++ {
		d := jittered(10 * time.Second)
		if d < 9*time.Second || d > 11*time.Second {
			t.Fatalf("jittered = %s", d)
		}
	}
}
