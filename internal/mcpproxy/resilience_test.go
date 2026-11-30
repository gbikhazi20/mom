package mcpproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/secrets"
)

// TestMain lets EnsureDaemon start this test binary as a real daemon process.
func TestMain(m *testing.M) {
	if os.Getenv("MOM_TEST_DAEMON") == "1" {
		p, err := env.Resolve()
		if err != nil {
			os.Exit(1)
		}
		if err := NewDaemon(p, secrets.FileStore{Path: filepath.Join(p.Home, "secrets.json")}).Serve(context.Background()); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

type rpcMsg struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
}

func readMsg(r *http.Request) rpcMsg {
	var msg rpcMsg
	_ = json.NewDecoder(r.Body).Decode(&msg)
	return msg
}

func writeJSON(w http.ResponseWriter, body string) {
	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, body)
}

func initResult(id json.RawMessage) string {
	return fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}}`, id)
}

func (h *testHost) start(t *testing.T) {
	t.Helper()
	h.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"agent","version":"1"}}}`)
	if h.receive(t)["result"] == nil {
		t.Fatal("initialize failed")
	}
	h.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
}

func errorOf(t *testing.T, msg map[string]any) map[string]any {
	t.Helper()
	e, ok := msg["error"].(map[string]any)
	if !ok {
		t.Fatalf("expected an error response, got %v", msg)
	}
	return e
}

func fastRetry(t *testing.T) {
	oldMin, oldMax := minRetry, maxRetry
	minRetry, maxRetry = 10*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { minRetry, maxRetry = oldMin, oldMax })
}

func TestRelayAnswersFailedRequestsAndKeepsRunning(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		msg := readMsg(r)
		switch msg.Method {
		case "initialize":
			writeJSON(w, initResult(msg.ID))
		case "tools/call":
			calls.Add(1)
			w.WriteHeader(503)
		case "tools/list":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(400)
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":null,"error":{"code":-32602,"message":"bad cursor"}}`)
		case "ping":
			writeJSON(w, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, msg.ID))
		default:
			w.WriteHeader(202)
		}
	}))
	t.Cleanup(upstream.Close)
	client, endpoint, _ := testDaemon(t, upstream.URL)
	host := newHost(t, client, endpoint)
	host.start(t)

	host.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"send_message"}}`)
	reply := host.receive(t)
	if reply["id"] != float64(2) || !strings.Contains(errorOf(t, reply)["message"].(string), "not replayed") {
		t.Fatalf("unexpected reply %v", reply)
	}
	if calls.Load() != 1 {
		t.Fatalf("call executed %d times", calls.Load())
	}

	host.send(t, `{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{"cursor":"x"}}`)
	reply = host.receive(t)
	if e := errorOf(t, reply); reply["id"] != float64(3) || e["code"] != float64(-32602) || e["message"] != "bad cursor" {
		t.Fatalf("server error was not passed through: %v", reply)
	}

	host.send(t, `{"jsonrpc":"2.0","id":4,"method":"ping"}`)
	if reply := host.receive(t); reply["id"] != float64(4) || reply["result"] == nil {
		t.Fatalf("relay stopped working after errors: %v", reply)
	}
}

func TestRelaySkipsEventsWithoutData(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		msg := readMsg(r)
		if msg.Method != "initialize" {
			w.WriteHeader(202)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "id: 0\ndata:\n\n: comment\n\nid: 1\ndata: "+initResult(msg.ID)+"\n\n")
	}))
	t.Cleanup(upstream.Close)
	client, endpoint, _ := testDaemon(t, upstream.URL)
	host := newHost(t, client, endpoint)
	host.start(t)
}

func TestRelayReconnectsStandaloneStream(t *testing.T) {
	fastRetry(t)
	var gets atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			w.Header().Set("Content-Type", "text/event-stream")
			if gets.Add(1) == 1 {
				fmt.Fprint(w, "id: e1\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/first\"}\n\n")
				return // the load balancer cuts the stream
			}
			if r.Header.Get("Last-Event-ID") != "e1" {
				t.Errorf("Last-Event-ID = %q", r.Header.Get("Last-Event-ID"))
			}
			fmt.Fprint(w, "id: e2\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/second\"}\n\n")
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
		case "POST":
			if msg := readMsg(r); msg.Method == "initialize" {
				w.Header().Set("Mcp-Session-Id", "s")
				writeJSON(w, initResult(msg.ID))
				return
			}
			w.WriteHeader(202)
		default:
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(upstream.Close)
	client, endpoint, _ := testDaemon(t, upstream.URL)
	host := newHost(t, client, endpoint)
	host.start(t)
	for _, want := range []string{"notifications/first", "notifications/second"} {
		if got := host.receive(t)["method"]; got != want {
			t.Fatalf("got %v, want %s", got, want)
		}
	}
}

func TestRelayRenewsExpiredSession(t *testing.T) {
	var mu sync.Mutex
	var sessions int
	expired := map[string]bool{}
	var seen []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		msg := readMsg(r)
		session := r.Header.Get("Mcp-Session-Id")
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, msg.Method+" "+string(msg.ID)+" "+session)
		if msg.Method == "initialize" {
			if session != "" {
				t.Error("initialize carried a session id")
			}
			sessions++
			w.Header().Set("Mcp-Session-Id", fmt.Sprint("s", sessions))
			writeJSON(w, initResult(msg.ID))
			return
		}
		if expired[session] {
			w.WriteHeader(404)
			return
		}
		if msg.Method == "tools/call" {
			writeJSON(w, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{"session":%q}}`, msg.ID, session))
			return
		}
		w.WriteHeader(202)
	}))
	t.Cleanup(upstream.Close)
	client, endpoint, _ := testDaemon(t, upstream.URL)
	host := newHost(t, client, endpoint)
	host.start(t)
	host.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"x"}}`)
	if reply := host.receive(t); reply["result"].(map[string]any)["session"] != "s1" {
		t.Fatalf("unexpected reply %v", reply)
	}
	mu.Lock()
	expired["s1"] = true
	mu.Unlock()
	host.send(t, `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"x"}}`)
	reply := host.receive(t)
	if reply["id"] != float64(3) || reply["result"].(map[string]any)["session"] != "s2" {
		t.Fatalf("request was not retried on a new session: %v", reply)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{
		`initialize 1 `,
		`notifications/initialized  s1`,
		`tools/call 2 s1`,
		`tools/call 3 s1`,
		`initialize "mom-reinitialize" `,
		`notifications/initialized  s2`,
		`tools/call 3 s2`,
	}
	if strings.Join(seen, "\n") != strings.Join(want, "\n") {
		t.Fatalf("upstream saw:\n%s\nwant:\n%s", strings.Join(seen, "\n"), strings.Join(want, "\n"))
	}
}

func TestRelayResumesPostStream(t *testing.T) {
	fastRetry(t)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			if r.Header.Get("Last-Event-ID") != "p1" {
				w.WriteHeader(405) // no standalone stream
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "id: p2\ndata: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"done\":true}}\n\n")
		case "POST":
			msg := readMsg(r)
			switch msg.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "s")
				writeJSON(w, initResult(msg.ID))
			case "tools/call":
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "id: p0\ndata:\n\nretry: 10\nid: p1\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
				// The server ends the stream before the response, as 2025-11-25 allows.
			default:
				w.WriteHeader(202)
			}
		default:
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(upstream.Close)
	client, endpoint, _ := testDaemon(t, upstream.URL)
	host := newHost(t, client, endpoint)
	host.start(t)
	host.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow"}}`)
	if host.receive(t)["method"] != "notifications/progress" {
		t.Fatal("progress lost")
	}
	if reply := host.receive(t); reply["id"] != float64(2) || reply["result"] == nil {
		t.Fatalf("response was not resumed: %v", reply)
	}
}

func TestRelayRestartsStoppedDaemon(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(405)
			return
		}
		msg := readMsg(r)
		if msg.ID == nil {
			w.WriteHeader(202)
			return
		}
		if msg.Method == "initialize" {
			writeJSON(w, initResult(msg.ID))
			return
		}
		writeJSON(w, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, msg.ID))
	}))
	t.Cleanup(upstream.Close)
	_, endpoint, d := testDaemon(t, upstream.URL)
	// Without keep-alives every request dials, so none can reach the stopped
	// daemon over a connection it is still draining.
	client := LocalClient(d.Paths.MCPSocket)
	client.Transport.(*http.Transport).DisableKeepAlives = true
	var restarts atomic.Int64
	ensure := func(context.Context) error {
		restarts.Add(1)
		// Like EnsureDaemon, start again if the stopping daemon still held the lock.
		for range 50 {
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- NewDaemon(d.Paths, d.Store).Serve(ctx) }()
			select {
			case <-done:
				cancel()
				time.Sleep(10 * time.Millisecond)
				continue
			case <-time.After(100 * time.Millisecond):
			}
			t.Cleanup(func() { cancel(); <-done })
			return waitReachable(d.Paths.MCPSocket, true)
		}
		return fmt.Errorf("daemon did not start")
	}
	input, w := io.Pipe()
	out, output := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	host := &testHost{input: w, output: json.NewDecoder(out), done: make(chan error, 1)}
	go func() { host.done <- Relay(ctx, client, endpoint, input, output, ensure) }()
	t.Cleanup(func() { cancel(); w.Close(); out.Close(); <-host.done })
	host.start(t)

	if err := Stop(context.Background(), d.Paths.MCPSocket); err != nil {
		t.Fatal(err)
	}
	if err := waitReachable(d.Paths.MCPSocket, false); err != nil {
		t.Fatal(err)
	}
	host.send(t, `{"jsonrpc":"2.0","id":2,"method":"ping"}`)
	if reply := host.receive(t); reply["id"] != float64(2) || reply["result"] == nil {
		t.Fatalf("request failed after daemon stopped: %v", reply)
	}
	if restarts.Load() != 1 {
		t.Fatalf("daemon restarted %d times", restarts.Load())
	}
}

func waitReachable(socket string, want bool) error {
	client := LocalClient(socket)
	defer client.CloseIdleConnections()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://mom/health")
		if err == nil {
			drainClose(resp)
		}
		if (err == nil) == want {
			return nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fmt.Errorf("daemon reachable != %v", want)
}

func TestDaemonStopLetsRunningRequestsFinish(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	streamEnded := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case "GET":
			w.Header().Set("Content-Type", "text/event-stream")
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
			select {
			case <-streamEnded:
			default:
				close(streamEnded)
			}
		case "POST":
			msg := readMsg(r)
			switch msg.Method {
			case "initialize":
				w.Header().Set("Mcp-Session-Id", "s")
				writeJSON(w, initResult(msg.ID))
			case "tools/call":
				close(started)
				<-release
				writeJSON(w, fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"result":{}}`, msg.ID))
			default:
				w.WriteHeader(202)
			}
		default:
			w.WriteHeader(204)
		}
	}))
	t.Cleanup(upstream.Close)
	client, endpoint, d := testDaemon(t, upstream.URL)
	host := newHost(t, client, endpoint)
	host.start(t)
	host.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"slow"}}`)
	<-started
	if err := Stop(context.Background(), d.Paths.MCPSocket); err != nil {
		t.Fatal(err)
	}
	if err := waitReachable(d.Paths.MCPSocket, false); err != nil {
		t.Fatal("stopping daemon kept accepting connections")
	}
	select {
	case <-streamEnded:
	case <-time.After(3 * time.Second):
		t.Fatal("standalone stream was not ended")
	}
	close(release)
	if reply := host.receive(t); reply["id"] != float64(2) || reply["result"] == nil {
		t.Fatalf("running request did not finish: %v", reply)
	}
}

func TestEnsureDaemonReplacesOtherBuild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	p := testPaths(t)
	t.Setenv("MOM_TEST_DAEMON", "1")
	old := NewDaemon(p, secrets.FileStore{Path: filepath.Join(p.Home, "secrets.json")})
	old.Build = "older-build"
	done := make(chan error, 1)
	go func() { done <- old.Serve(context.Background()) }()
	if err := waitReachable(p.MCPSocket, true); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := EnsureDaemon(ctx, p, exe)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = Stop(context.Background(), p.MCPSocket) })
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("old daemon kept running")
	}
	resp, err := client.Get("http://mom/health")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var health struct{ Build string }
	if err := json.NewDecoder(resp.Body).Decode(&health); err != nil || health.Build != buildID(exe) {
		t.Fatalf("health %+v, err %v", health, err)
	}
}
