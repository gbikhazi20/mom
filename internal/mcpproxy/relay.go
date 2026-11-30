package mcpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
)

const maxFrame = 16 << 20

type relay struct {
	generation       string
	ctx              context.Context
	client           *http.Client
	endpoint         string
	output           io.Writer
	mu               sync.Mutex
	writeMu          sync.Mutex
	session, version string
	initializeID     json.RawMessage
	listening        bool
	failed           chan error
}

// Relay preserves JSON-RPC messages and gives each caller its own HTTP session.
func Relay(ctx context.Context, client *http.Client, endpoint string, input io.Reader, output io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	r := &relay{ctx: ctx, client: client, endpoint: endpoint, output: output, failed: make(chan error, 1)}
	defer func() {
		cancel()
		if closer, ok := input.(io.Closer); ok {
			_ = closer.Close()
		}
		r.closeSession()
	}()
	slots := make(chan struct{}, 64)
	go func() {
		scan := bufio.NewScanner(input)
		scan.Buffer(make([]byte, 4096), maxFrame)
		for scan.Scan() {
			data := bytes.Clone(scan.Bytes())
			if len(bytes.TrimSpace(data)) == 0 {
				continue
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if err := json.Unmarshal(data, &msg); err != nil {
				r.fail(errors.New("invalid JSON-RPC frame"))
				return
			}
			if msg.Method == "initialize" {
				r.mu.Lock()
				r.initializeID = bytes.Clone(msg.ID)
				r.mu.Unlock()
			}
			if msg.Method == "notifications/initialized" {
				if err := r.post(data); err != nil {
					r.fail(err)
					return
				}
				continue
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func() {
				defer func() { <-slots }()
				if err := r.post(data); err != nil {
					r.fail(err)
				}
			}()
		}
		if err := scan.Err(); err != nil {
			r.fail(err)
		} else {
			r.fail(io.EOF)
		}
	}()
	select {
	case err := <-r.failed:
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *relay) fail(err error) {
	select {
	case r.failed <- err:
	default:
	}
}

func (r *relay) request(ctx context.Context, method string, data []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, r.endpoint, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	if method == "POST" {
		req.Header.Set("Content-Type", "application/json")
	}
	r.mu.Lock()
	if r.generation != "" {
		req.Header.Set("X-Mom-Credential-Generation", r.generation)
	}
	if r.session != "" {
		req.Header.Set("Mcp-Session-Id", r.session)
	}
	if r.version != "" {
		req.Header.Set("MCP-Protocol-Version", r.version)
	}
	r.mu.Unlock()
	var frame struct {
		Params struct {
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	if len(data) > 0 && json.Unmarshal(data, &frame) == nil {
		var version string
		_ = json.Unmarshal(frame.Params.Meta["io.modelcontextprotocol/protocolVersion"], &version)
		if version != "" {
			req.Header.Set("MCP-Protocol-Version", version)
		}
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("MCP connection failed; the request was not replayed: %w", err)
	}
	if generation := resp.Header.Get("X-Mom-Credential-Generation"); generation != "" {
		r.mu.Lock()
		r.generation = generation
		r.mu.Unlock()
	}
	return resp, nil
}

func (r *relay) post(data []byte) error {
	resp, err := r.request(r.ctx, "POST", data)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 202 || resp.StatusCode == 204 {
		return nil
	}
	if resp.StatusCode != 200 {
		return responseError(resp)
	}
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" {
		r.mu.Lock()
		r.session = session
		r.mu.Unlock()
	}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		return r.events(resp.Body, true)
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return errors.New("MCP response has unsupported content type")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFrame+1))
	if err != nil {
		return err
	}
	if len(body) > maxFrame {
		return errors.New("MCP response exceeds frame limit")
	}
	_, err = r.deliver(body)
	return err
}

func responseError(resp *http.Response) error {
	switch resp.StatusCode {
	case 401:
		return errors.New("MCP authorization required; run mom mcp login <server>")
	case 403:
		return errors.New("MCP access denied; check scopes and workspace approval, then run mom mcp login <server>")
	case 404:
		return errors.New("MCP endpoint or session is unavailable; reconnect the agent")
	default:
		return fmt.Errorf("MCP request failed (HTTP %d); the request was not replayed", resp.StatusCode)
	}
}

func (r *relay) deliver(data []byte) (bool, error) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return false, errors.New("upstream sent invalid JSON-RPC")
	}
	var start bool
	r.mu.Lock()
	if len(r.initializeID) != 0 && bytes.Equal(msg.ID, r.initializeID) {
		var result struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(msg.Result, &result)
		if result.ProtocolVersion != "" {
			switch result.ProtocolVersion {
			case "2025-03-26", "2025-06-18", "2025-11-25", "2026-07-28":
			default:
				r.mu.Unlock()
				return false, fmt.Errorf("unsupported MCP protocol version %q", result.ProtocolVersion)
			}
			r.version = result.ProtocolVersion
			start = !r.listening && r.version < "2026-07-28"
			r.listening = true
		}
	}
	r.mu.Unlock()
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return false, err
	}
	r.writeMu.Lock()
	_, err := fmt.Fprintln(r.output, compact.String())
	r.writeMu.Unlock()
	if start {
		go r.listen()
	}
	return len(msg.ID) != 0 && (len(msg.Result) != 0 || len(msg.Error) != 0), err
}

func (r *relay) listen() {
	resp, err := r.request(r.ctx, "GET", nil)
	if err != nil {
		r.fail(err)
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode == 405 {
		return
	}
	if resp.StatusCode != 200 {
		r.fail(responseError(resp))
		return
	}
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		r.fail(errors.New("MCP event stream has unsupported content type"))
		return
	}
	if err := r.events(resp.Body, false); err != nil {
		r.fail(err)
	}
}

func (r *relay) events(input io.Reader, stopOnResponse bool) error {
	scan := bufio.NewScanner(input)
	scan.Buffer(make([]byte, 4096), maxFrame)
	var data strings.Builder
	dispatch := func() (bool, error) {
		if data.Len() == 0 {
			return false, nil
		}
		value := strings.TrimSuffix(data.String(), "\n")
		data.Reset()
		return r.deliver([]byte(value))
	}
	for scan.Scan() {
		line := scan.Text()
		if line == "" {
			response, err := dispatch()
			if err != nil {
				return err
			}
			if response && stopOnResponse {
				return nil
			}
		} else if value, ok := strings.CutPrefix(line, "data:"); ok {
			value = strings.TrimPrefix(value, " ")
			if data.Len()+len(value)+1 > maxFrame {
				return errors.New("MCP event exceeds frame limit")
			}
			data.WriteString(value)
			data.WriteByte('\n')
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	return errors.New("MCP stream disconnected; reconnect the agent (requests were not replayed)")
}

func (r *relay) closeSession() {
	r.mu.Lock()
	session := r.session
	r.mu.Unlock()
	if session == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	resp, err := r.request(ctx, "DELETE", nil)
	if err == nil {
		resp.Body.Close()
	}
}
