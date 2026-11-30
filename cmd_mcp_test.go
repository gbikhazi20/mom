package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/mcpproxy"
	"github.com/gbikhazi20/mom/internal/secrets"
)

func TestMCPStatusChecksConnectionByDefault(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" {
			w.WriteHeader(405)
			return
		}
		if r.Method == "DELETE" {
			w.WriteHeader(204)
			return
		}
		var message struct {
			ID     int    `json:"id"`
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&message); err != nil {
			t.Error(err)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch message.Method {
		case "initialize":
			fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2025-11-25","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}}`)
		case "notifications/initialized":
			w.WriteHeader(202)
		case "tools/list":
			fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%d,"result":{"tools":[{"name":"search"}]}}`, message.ID)
		default:
			t.Errorf("unexpected method %s", message.Method)
			w.WriteHeader(400)
		}
	}))
	defer upstream.Close()
	home, err := os.MkdirTemp("/private/tmp", "mom-status-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(home)
	p := env.ForHome(home)
	if err := os.MkdirAll(filepath.Dir(p.MCPFile), 0700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("[servers.test]\nproxy = true\nurl = %q\n", upstream.URL)
	if err := os.WriteFile(p.MCPFile, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	store := filepath.Join(home, "secrets.json")
	t.Setenv("MOM_SECRETS_FILE", store)
	ctx, cancel := context.WithCancel(context.Background())
	daemon := mcpproxy.NewDaemon(p, secrets.FileStore{Path: store})
	done := make(chan error, 1)
	go func() { done <- daemon.Serve(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	client := mcpproxy.LocalClient(p.MCPSocket)
	defer client.CloseIdleConnections()
	deadline := time.Now().Add(3 * time.Second)
	for {
		response, err := client.Get("http://mom/health")
		if err == nil {
			response.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("daemon did not start")
		}
		time.Sleep(10 * time.Millisecond)
	}
	output, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()
	original := os.Stdout
	os.Stdout = writer
	defer func() { os.Stdout = original; writer.Close() }()
	code := runMCPCommand(p, []string{"status", "test", "--json"})
	writer.Close()
	os.Stdout = original
	data, err := io.ReadAll(output)
	if err != nil {
		t.Fatal(err)
	}
	var rows []mcpproxy.Status
	if err := json.Unmarshal(data, &rows); err != nil {
		t.Fatal(err)
	}
	if code != 0 || len(rows) != 1 || rows[0].Connection != "connected" || rows[0].Discovery != "available" || rows[0].Tools != 1 {
		t.Fatalf("status did not check the connection: exit=%d rows=%+v", code, rows)
	}
}
