package mcpproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestConnectionCheckDiscoversPagesWithoutCallingTools(t *testing.T) {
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
			ID     int    `json:"id"`
			Method string `json:"method"`
			Params struct {
				Cursor string `json:"cursor"`
			} `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&msg)
		w.Header().Set("Content-Type", "application/json")
		switch msg.Method {
		case "initialize":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}}`)
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			if msg.Params.Cursor == "" {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"first"}],"nextCursor":"next"}}`, msg.ID)
			} else if msg.Params.Cursor == "next" {
				fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"second"}]}}`, msg.ID)
			} else {
				t.Error("cursor changed")
			}
		default:
			t.Errorf("health check sent %q", msg.Method)
			w.WriteHeader(400)
		}
	}))
	defer upstream.Close()
	client, _, d := testDaemon(t, upstream.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := Statuses(ctx, d.Paths, d.Store, "")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows %v: %v", rows, err)
	}
	if rows[0].Connection != "not_checked" || rows[0].Authentication != "not_required" {
		t.Fatalf("incorrect local status %+v", rows[0])
	}
	Check(ctx, client, &rows[0])
	if rows[0].Error != "" || rows[0].Connection != "connected" || rows[0].Discovery != "available" || rows[0].Tools != 2 {
		t.Fatalf("incorrect check %+v", rows[0])
	}
}

func TestConnectionCheckDeadlineUnblocksPendingInput(t *testing.T) {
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
			Method string `json:"method"`
		}
		json.NewDecoder(r.Body).Decode(&msg)
		if msg.Method == "initialize" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}}`)
			return
		}
		<-r.Context().Done()
	}))
	defer upstream.Close()
	client, _, _ := testDaemon(t, upstream.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	row := Status{Name: "test", Mode: "proxy"}
	done := make(chan struct{})
	go func() { Check(ctx, client, &row); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("health check blocked past its deadline")
	}
	if row.Error == "" {
		t.Fatal("deadline was not reported")
	}
}

func TestRelayForwardsStatelessProtocolMetadata(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(405)
			return
		}
		if r.Header.Get("MCP-Protocol-Version") != "2026-07-28" {
			t.Error("stateless protocol header was lost")
		}
		var msg map[string]any
		json.NewDecoder(r.Body).Decode(&msg)
		if msg["method"] != "server/discover" || msg["vendor"] != true {
			t.Error("stateless message changed")
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"supportedVersions":["2026-07-28"],"vendor":true}}`)
	}))
	defer upstream.Close()
	client, endpoint, _ := testDaemon(t, upstream.URL)
	host := newHost(t, client, endpoint)
	host.send(t, `{"jsonrpc":"2.0","id":1,"method":"server/discover","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}},"vendor":true}`)
	if host.receive(t)["result"].(map[string]any)["vendor"] != true {
		t.Fatal("stateless result changed")
	}
}
