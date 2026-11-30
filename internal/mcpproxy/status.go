package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/mcp"
	"github.com/gbikhazi20/mom/internal/secrets"
)

type Status struct {
	Name           string `json:"name"`
	Mode           string `json:"mode"`
	Authentication string `json:"authentication"`
	Connection     string `json:"connection"`
	Discovery      string `json:"discovery"`
	Tools          int    `json:"tools,omitempty"`
	Error          string `json:"error,omitempty"`
}

func Statuses(ctx context.Context, paths env.Paths, store secrets.Store, name string) ([]Status, error) {
	f, err := mcp.Load(paths.MCPFile)
	if err != nil {
		return nil, err
	}
	rows := make([]Status, 0)
	if f == nil {
		return rows, nil
	}
	if name != "" {
		if _, ok := f.Servers[name]; !ok {
			return nil, fmt.Errorf("unknown MCP server %q", name)
		}
	}
	credentials := newCredentials(paths, store)
	for _, n := range mcp.SortedNames(f.Servers) {
		if name != "" && n != name {
			continue
		}
		s := f.Servers[n]
		row := Status{Name: n, Mode: "direct", Authentication: "agent_managed", Connection: "not_checked", Discovery: "not_checked"}
		if s.Proxy {
			row.Mode = "proxy"
			if err := s.ValidateProxy(); err != nil {
				row.Error = err.Error()
				row.Authentication = "invalid_configuration"
			} else if resolved, err := s.Resolved(store); err != nil {
				row.Authentication = "storage_unavailable"
				row.Error = "upstream secret unavailable"
			} else {
				row.Authentication = credentials.status(ctx, n, resolved)
			}
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func Check(ctx context.Context, client *http.Client, row *Status) {
	if row.Mode != "proxy" || row.Error != "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	input, writer := io.Pipe()
	reader, output := io.Pipe()
	done := make(chan struct{})
	go func() {
		err := Relay(ctx, client, "http://mom/mcp/"+url.PathEscape(row.Name), input, output, nil)
		output.CloseWithError(err)
		close(done)
	}()
	defer func() { cancel(); writer.Close(); reader.Close(); input.Close(); <-done }()
	decoder := json.NewDecoder(reader)
	nextID := 0
	call := func(method string, params any) (json.RawMessage, error) {
		nextID++
		data, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": nextID, "method": method, "params": params})
		if _, err := fmt.Fprintln(writer, string(data)); err != nil {
			return nil, err
		}
		for {
			var message struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if err := decoder.Decode(&message); err != nil {
				return nil, err
			}
			if message.Method != "" {
				if len(message.ID) > 0 {
					return nil, errors.New("unexpected server request during health check")
				}
				continue
			}
			if len(message.Error) > 0 {
				var rpc struct {
					Message string `json:"message"`
				}
				if json.Unmarshal(message.Error, &rpc) == nil && rpc.Message != "" {
					return nil, errors.New(rpc.Message)
				}
				return nil, errors.New("MCP health-check request was rejected")
			}
			if len(message.Result) == 0 {
				return nil, errors.New("invalid MCP health-check response")
			}
			return message.Result, nil
		}
	}
	row.Connection = "failed"
	result, err := call("initialize", map[string]any{"protocolVersion": "2025-11-25", "capabilities": map[string]any{}, "clientInfo": map[string]string{"name": "mom-doctor", "version": "1"}})
	if err != nil {
		row.Error = err.Error()
		return
	}
	row.Connection = "connected"
	var init struct {
		Capabilities struct {
			Tools *json.RawMessage `json:"tools"`
		} `json:"capabilities"`
	}
	if json.Unmarshal(result, &init) != nil {
		row.Error = "invalid initialize result"
		return
	}
	if _, err := fmt.Fprintln(writer, `{"jsonrpc":"2.0","method":"notifications/initialized"}`); err != nil {
		row.Error = err.Error()
		return
	}
	if init.Capabilities.Tools == nil {
		row.Discovery = "not_supported"
		return
	}
	seen := map[string]bool{}
	cursor := ""
	for range 128 {
		params := map[string]string{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		result, err := call("tools/list", params)
		if err != nil {
			row.Discovery = "failed"
			row.Error = err.Error()
			return
		}
		var page struct {
			Tools      []json.RawMessage `json:"tools"`
			NextCursor string            `json:"nextCursor"`
		}
		if json.Unmarshal(result, &page) != nil {
			row.Discovery = "failed"
			row.Error = "invalid tools/list result"
			return
		}
		row.Tools += len(page.Tools)
		if page.NextCursor == "" {
			row.Discovery = "available"
			return
		}
		if seen[page.NextCursor] {
			break
		}
		seen[page.NextCursor] = true
		cursor = page.NextCursor
	}
	row.Discovery = "failed"
	row.Error = "tool discovery pagination did not terminate"
}
