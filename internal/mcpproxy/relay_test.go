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

func testPaths(t *testing.T) env.Paths {
	t.Helper()
	home, err := os.MkdirTemp("/private/tmp", "mom-proxy-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	p := env.ForHome(home)
	if err := os.MkdirAll(filepath.Dir(p.MCPFile), 0700); err != nil {
		t.Fatal(err)
	}
	return p
}

func testDaemon(t *testing.T, upstream string) (*http.Client, string, *Daemon) {
	t.Helper()
	p := testPaths(t)
	if err := os.WriteFile(p.MCPFile, []byte("[servers.test]\nproxy = true\nurl = "+fmt.Sprintf("%q", upstream)+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	d := NewDaemon(p, secrets.FileStore{Path: filepath.Join(p.Home, "secrets.json")})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Serve(ctx) }()
	client := LocalClient(p.MCPSocket)
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err := client.Get("http://mom/health")
		if err == nil {
			drainClose(resp)
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
		client.CloseIdleConnections()
	})
	return client, "http://mom/mcp/test", d
}

type testHost struct {
	input  *io.PipeWriter
	output *json.Decoder
	done   chan error
}

func newHost(t *testing.T, client *http.Client, endpoint string) *testHost {
	t.Helper()
	input, w := io.Pipe()
	out, output := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	h := &testHost{input: w, output: json.NewDecoder(out), done: make(chan error, 1)}
	go func() { h.done <- Relay(ctx, client, endpoint, input, output) }()
	t.Cleanup(func() {
		cancel()
		w.Close()
		out.Close()
		input.Close()
		output.Close()
		<-h.done
	})
	return h
}
func (h *testHost) send(t *testing.T, s string) {
	t.Helper()
	if _, err := fmt.Fprintln(h.input, s); err != nil {
		t.Fatal(err)
	}
}
func (h *testHost) receive(t *testing.T) map[string]any {
	t.Helper()
	var msg map[string]any
	if err := h.output.Decode(&msg); err != nil {
		t.Fatal(err)
	}
	return msg
}

func TestRelayIndependentSessionsAndBidirectionalMessages(t *testing.T) {
	var next atomic.Int64
	var mu sync.Mutex
	replies := map[string]chan struct{}{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.WriteHeader(405)
			return
		}
		if r.Method == "DELETE" {
			w.WriteHeader(204)
			return
		}
		var msg struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&msg); err != nil {
			t.Error(err)
			return
		}
		if msg.Method == "initialize" {
			session := fmt.Sprint(next.Add(1))
			mu.Lock()
			replies[session] = make(chan struct{})
			mu.Unlock()
			w.Header().Set("Mcp-Session-Id", session)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{"listChanged":true}},"serverInfo":{"name":"upstream","version":"1"},"vendor":"kept"}}`)
			return
		}
		session := r.Header.Get("Mcp-Session-Id")
		mu.Lock()
		reply := replies[session]
		mu.Unlock()
		if reply == nil {
			t.Error("session was not preserved")
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("MCP-Protocol-Version") != "2025-11-25" {
			t.Error("protocol version missing")
		}
		switch msg.Method {
		case "":
			close(reply)
			w.WriteHeader(202)
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":\"server-request\",\"method\":\"roots/list\",\"params\":{\"vendor\":true}}\n\n")
			http.NewResponseController(w).Flush()
			select {
			case <-reply:
			case <-r.Context().Done():
				return
			}
			fmt.Fprintf(w, "data: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"tools\":[{\"name\":\"search\",\"description\":\"original\",\"inputSchema\":{\"type\":\"object\"},\"vendor\":true}],\"nextCursor\":%q}}\n\n", session)
		}
	}))
	defer upstream.Close()
	client, endpoint, _ := testDaemon(t, upstream.URL)
	var sessions []string
	for range 2 {
		host := newHost(t, client, endpoint)
		host.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{"roots":{}},"clientInfo":{"name":"agent","version":"1"}}}`)
		result := host.receive(t)["result"].(map[string]any)
		if result["vendor"] != "kept" {
			t.Fatal("initialize metadata changed")
		}
		host.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		host.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{"cursor":"original"}}`)
		if host.receive(t)["method"] != "notifications/tools/list_changed" {
			t.Fatal("notification lost")
		}
		request := host.receive(t)
		if request["method"] != "roots/list" || request["params"].(map[string]any)["vendor"] != true {
			t.Fatal("server request changed")
		}
		host.send(t, `{"jsonrpc":"2.0","id":"server-request","result":{"roots":[]}}`)
		result = host.receive(t)["result"].(map[string]any)
		sessions = append(sessions, result["nextCursor"].(string))
		tool := result["tools"].([]any)[0].(map[string]any)
		if tool["name"] != "search" || tool["description"] != "original" || tool["vendor"] != true {
			t.Fatal("tool definition changed")
		}
	}
	if sessions[0] == sessions[1] {
		t.Fatal("agents shared a session")
	}
}

func TestRelayDoesNotReplayFailedToolCall(t *testing.T) {
	var calls atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(503) }))
	defer upstream.Close()
	client, endpoint, _ := testDaemon(t, upstream.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	input, w := io.Pipe()
	defer input.Close()
	defer w.Close()
	go func() {
		fmt.Fprintln(w, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send_message"}}`)
	}()
	err := Relay(ctx, client, endpoint, input, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not replayed") {
		t.Fatalf("unexpected error %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("call executed %d times", calls.Load())
	}
}

func TestDaemonRejectsForeignHost(t *testing.T) {
	p := testPaths(t)
	d := NewDaemon(p, secrets.FileStore{Path: filepath.Join(p.Home, "secrets.json")})
	req := httptest.NewRequest("GET", "http://untrusted/health", nil)
	w := httptest.NewRecorder()
	d.ServeHTTP(w, req)
	if w.Code != 403 {
		t.Fatalf("HTTP %d", w.Code)
	}
}

func TestRelayStandaloneNotificationsAndCancellation(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "DELETE" {
			w.WriteHeader(204)
			return
		}
		if r.Method == "GET" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/tools/list_changed\"}\n\n")
			http.NewResponseController(w).Flush()
			<-r.Context().Done()
			return
		}
		var msg struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&msg)
		switch msg.Method {
		case "initialize":
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Mcp-Session-Id", "session")
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}}`)
		case "tools/call":
			w.Header().Set("Content-Type", "text/event-stream")
			http.NewResponseController(w).Flush()
			close(started)
			select {
			case <-cancelled:
			case <-r.Context().Done():
				return
			}
			fmt.Fprint(w, "data: {\"jsonrpc\":\"2.0\",\"id\":2,\"error\":{\"code\":-32800,\"message\":\"cancelled\"}}\n\n")
		case "notifications/cancelled":
			if !strings.Contains(string(msg.Params), `"requestId":2`) {
				t.Error("cancellation request ID changed")
			}
			close(cancelled)
			w.WriteHeader(202)
		default:
			w.WriteHeader(202)
		}
	}))
	defer upstream.Close()
	client, endpoint, _ := testDaemon(t, upstream.URL)
	host := newHost(t, client, endpoint)
	host.send(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`)
	host.receive(t)
	if host.receive(t)["method"] != "notifications/tools/list_changed" {
		t.Fatal("standalone notification lost")
	}
	host.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	host.send(t, `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"wait"}}`)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("call did not start")
	}
	host.send(t, `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":2}}`)
	if host.receive(t)["error"].(map[string]any)["code"] != float64(-32800) {
		t.Fatal("cancellation response lost")
	}
}
