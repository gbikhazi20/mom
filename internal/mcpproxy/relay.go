package mcpproxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const maxFrame = 16 << 20

// reinitializeID marks the initialize request the relay replays on its own when
// the upstream session expires; its response never reaches the agent.
const reinitializeID = `"mom-reinitialize"`

// Reconnect delays for event streams. Variables so tests can shorten them.
var (
	minRetry = 500 * time.Millisecond
	maxRetry = 30 * time.Second
)

// Error policy, kept in one place:
//   - A failed agent request gets a JSON-RPC error for its id and the relay keeps
//     running. Failed notifications and responses are dropped, since JSON-RPC has
//     nowhere to report them. A request that may have reached the server is never
//     replayed.
//   - A dropped event stream reconnects, resuming with Last-Event-ID when the
//     server sent event ids.
//   - HTTP 404 for a request that carried a session id means the session expired:
//     the relay replays the agent's initialize to open a new session and retries
//     the request once, since the server did not process it.
//   - When the daemon can't be reached, a POST restarts it and retries, since a
//     failed dial means nothing was sent.
//   - Only a fatalError ends the relay: the agent's pipe is broken, the agent sent
//     something that is not JSON, or the server chose a protocol version the relay
//     can't speak.
type fatalError struct{ error }

func (e fatalError) Unwrap() error { return e.error }

// upstreamError is an HTTP error status from the daemon or the server. rpc holds
// the JSON-RPC error object from the body, when the server sent one.
type upstreamError struct {
	status int
	detail string
	rpc    json.RawMessage
}

func (e *upstreamError) Error() string {
	var msg string
	switch e.status {
	case 401:
		msg = "MCP authorization required; run mom mcp login <server>"
	case 403:
		msg = "MCP access denied; check scopes and workspace approval, then run mom mcp login <server>"
	case 404:
		msg = "MCP endpoint or session is unavailable; reconnect the agent"
	default:
		msg = fmt.Sprintf("MCP request failed (HTTP %d); the request was not replayed", e.status)
	}
	if e.detail != "" {
		msg += " (" + e.detail + ")"
	}
	return msg
}

func responseError(resp *http.Response) error {
	e := &upstreamError{status: resp.StatusCode}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	contentType := resp.Header.Get("Content-Type")
	if strings.HasPrefix(contentType, "application/json") {
		var msg struct {
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(body, &msg) == nil && len(msg.Error) != 0 && string(msg.Error) != "null" {
			e.rpc = msg.Error
		}
	} else if strings.HasPrefix(contentType, "text/plain") {
		line, _, _ := strings.Cut(strings.TrimSpace(string(body)), "\n")
		if len(line) > 200 {
			line = line[:200]
		}
		e.detail = line
	}
	return e
}

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
}

func (m message) isRequest() bool {
	return m.Method != "" && len(m.ID) != 0 && string(m.ID) != "null"
}

type relay struct {
	ctx      context.Context
	client   *http.Client
	endpoint string
	output   io.Writer
	ensure   func(context.Context) error
	failed   chan error

	writeMu  sync.Mutex
	ensureMu sync.Mutex
	reinitMu sync.Mutex

	mu           sync.Mutex
	generation   string
	session      string
	version      string
	initializeID json.RawMessage
	initialize   []byte // the agent's initialize request, replayed when the session expires
	initialized  bool   // the agent has sent notifications/initialized
	stopListen   context.CancelFunc
}

// Relay preserves JSON-RPC messages and gives each caller its own HTTP session.
// ensure, when non-nil, starts the daemon again after a POST can't reach it.
func Relay(ctx context.Context, client *http.Client, endpoint string, input io.Reader, output io.Writer, ensure func(context.Context) error) error {
	ctx, cancel := context.WithCancel(ctx)
	r := &relay{ctx: ctx, client: client, endpoint: endpoint, output: output, ensure: ensure, failed: make(chan error, 1)}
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
			var msg message
			if err := json.Unmarshal(data, &msg); err != nil {
				r.fail(fatalError{errors.New("invalid JSON-RPC frame")})
				return
			}
			switch msg.Method {
			case "initialize":
				r.mu.Lock()
				r.initializeID = bytes.Clone(msg.ID)
				r.initialize = data
				r.mu.Unlock()
			case "notifications/initialized":
				r.mu.Lock()
				r.initialized = true
				r.mu.Unlock()
				// Sent in order: the server must see it before the requests that follow.
				r.send(data, msg)
				continue
			}
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func() {
				defer func() { <-slots }()
				r.send(data, msg)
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

// send posts one agent message and applies the error policy to the outcome.
func (r *relay) send(data []byte, msg message) {
	err := r.post(data, msg)
	if err == nil || r.ctx.Err() != nil {
		return
	}
	var fatal fatalError
	if errors.As(err, &fatal) {
		r.fail(err)
		return
	}
	if msg.isRequest() {
		r.reply(msg.ID, err)
	}
}

// reply answers an agent request with a JSON-RPC error, passing the server's
// own error object through when it sent one.
func (r *relay) reply(id json.RawMessage, err error) {
	var obj json.RawMessage
	var upstream *upstreamError
	if errors.As(err, &upstream) && upstream.rpc != nil {
		obj = upstream.rpc
	} else {
		obj, _ = json.Marshal(map[string]any{"code": -32603, "message": err.Error()})
	}
	data, _ := json.Marshal(struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   json.RawMessage `json:"error"`
	}{"2.0", id, obj})
	if err := r.write(data); err != nil {
		r.fail(err)
	}
}

func (r *relay) write(data []byte) error {
	var compact bytes.Buffer
	if err := json.Compact(&compact, data); err != nil {
		return errors.New("upstream sent invalid JSON-RPC")
	}
	compact.WriteByte('\n')
	r.writeMu.Lock()
	defer r.writeMu.Unlock()
	if _, err := r.output.Write(compact.Bytes()); err != nil {
		return fatalError{fmt.Errorf("write to agent: %w", err)}
	}
	return nil
}

// request sends one HTTP request to the daemon. fresh leaves out the session,
// as an initialize must. It returns the session id the request carried.
func (r *relay) request(ctx context.Context, method string, data []byte, lastEventID string, fresh bool) (*http.Response, string, error) {
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, method, r.endpoint, bytes.NewReader(data))
		if err != nil {
			return nil, "", err
		}
		req.Header.Set("Accept", "application/json, text/event-stream")
		if method == "POST" {
			req.Header.Set("Content-Type", "application/json")
		}
		if lastEventID != "" {
			req.Header.Set("Last-Event-ID", lastEventID)
		}
		var session string
		r.mu.Lock()
		if r.generation != "" {
			req.Header.Set("X-Mom-Credential-Generation", r.generation)
		}
		if !fresh {
			session = r.session
			if r.version != "" {
				req.Header.Set("MCP-Protocol-Version", r.version)
			}
		}
		r.mu.Unlock()
		if session != "" {
			req.Header.Set("Mcp-Session-Id", session)
		}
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
			// Only agent activity restarts the daemon, so mom mcp stop isn't undone
			// by an idle agent's event stream reconnecting.
			if method == "POST" && attempt == 0 && dialFailed(err) && r.redial(ctx) == nil {
				continue
			}
			return nil, "", fmt.Errorf("MCP connection failed; the request was not replayed: %w", err)
		}
		if generation := resp.Header.Get("X-Mom-Credential-Generation"); generation != "" {
			r.mu.Lock()
			r.generation = generation
			r.mu.Unlock()
		}
		return resp, session, nil
	}
}

// dialFailed reports whether the daemon could not be reached at all, so the
// request certainly was not sent.
func dialFailed(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func (r *relay) redial(ctx context.Context) error {
	if r.ensure == nil {
		return errors.New("daemon restart unavailable")
	}
	r.ensureMu.Lock()
	defer r.ensureMu.Unlock()
	return r.ensure(ctx)
}

func (r *relay) post(data []byte, msg message) error {
	resp, session, err := r.request(r.ctx, "POST", data, "", msg.Method == "initialize")
	if err != nil {
		return err
	}
	if resp.StatusCode == 404 && session != "" {
		resp.Body.Close()
		if err := r.reinitialize(session); err != nil {
			return err
		}
		if msg.Method == "notifications/initialized" {
			return nil // reinitialize already sent it
		}
		if resp, _, err = r.request(r.ctx, "POST", data, "", false); err != nil {
			return err
		}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == 202 || resp.StatusCode == 204:
		return nil
	case resp.StatusCode != 200:
		return responseError(resp)
	}
	if session := resp.Header.Get("Mcp-Session-Id"); session != "" {
		r.mu.Lock()
		r.session = session
		r.mu.Unlock()
	}
	if isEventStream(resp) {
		return r.stream(resp.Body, msg)
	}
	body, err := readJSON(resp)
	if err != nil {
		return err
	}
	_, err = r.deliver(body)
	return err
}

func isEventStream(resp *http.Response) bool {
	return strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")
}

func readJSON(resp *http.Response) ([]byte, error) {
	if !strings.HasPrefix(resp.Header.Get("Content-Type"), "application/json") {
		return nil, errors.New("MCP response has unsupported content type")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxFrame+1))
	if err != nil {
		return nil, fmt.Errorf("MCP response was cut off; the request was not replayed: %w", err)
	}
	if len(body) > maxFrame {
		return nil, errors.New("MCP response exceeds frame limit")
	}
	return body, nil
}

// stream reads a POST's event stream until the response arrives. A server may
// end the stream early; when it sent event ids, the relay resumes it with GET
// and Last-Event-ID, as the spec describes.
func (r *relay) stream(body io.Reader, msg message) error {
	var lastID string
	var retry time.Duration
	responded, err := r.events(body, true, &lastID, &retry, r.deliver)
	for failures := 0; !responded; failures++ {
		if err != nil {
			return err
		}
		if !msg.isRequest() {
			return nil
		}
		if lastID == "" || failures == 5 {
			return errors.New("MCP stream ended before the response arrived; the request was not replayed")
		}
		if !sleep(r.ctx, max(retry, minRetry)) {
			return r.ctx.Err()
		}
		resp, _, reqErr := r.request(r.ctx, "GET", nil, lastID, false)
		if reqErr != nil {
			continue
		}
		if resp.StatusCode != 200 || !isEventStream(resp) {
			err := responseError(resp)
			resp.Body.Close()
			return err
		}
		before := lastID
		responded, err = r.events(resp.Body, true, &lastID, &retry, r.deliver)
		resp.Body.Close()
		if lastID != before {
			failures = -1 // the stream made progress, so keep following it
		}
	}
	return nil
}

// listen holds the standalone GET stream for server-initiated messages and
// reconnects whenever it drops, until ctx ends.
func (r *relay) listen(ctx context.Context) {
	var lastID string
	var retry time.Duration
	delay := minRetry
	for {
		resp, _, err := r.request(ctx, "GET", nil, lastID, false)
		if ctx.Err() != nil {
			if err == nil {
				resp.Body.Close()
			}
			return
		}
		if err == nil {
			switch {
			case resp.StatusCode == 405:
				resp.Body.Close()
				return // the server offers no standalone stream
			case resp.StatusCode == 404:
				resp.Body.Close()
				return // the session expired; the next request re-initializes and listens again
			case resp.StatusCode == 200 && isEventStream(resp):
				opened := time.Now()
				_, err = r.events(resp.Body, false, &lastID, &retry, r.deliver)
				if time.Since(opened) > 10*time.Second {
					delay = minRetry
				}
			}
			resp.Body.Close()
			var fatal fatalError
			if errors.As(err, &fatal) {
				r.fail(err)
				return
			}
		}
		if !sleep(ctx, max(delay, retry)) {
			return
		}
		delay = min(delay*2, maxRetry)
	}
}

func sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// events reads server-sent events and passes each message to handle. It returns
// when a response arrives (if stopOnResponse) or the stream ends; an ended
// stream is not an error, since callers decide whether to resume. Errors come
// only from handle or an oversized event.
func (r *relay) events(input io.Reader, stopOnResponse bool, lastID *string, retry *time.Duration, handle func([]byte) (bool, error)) (bool, error) {
	scan := bufio.NewScanner(input)
	scan.Buffer(make([]byte, 4096), maxFrame)
	var data strings.Builder
	for scan.Scan() {
		line := scan.Text()
		if line == "" {
			value := strings.TrimSuffix(data.String(), "\n")
			data.Reset()
			// An event without data, such as the priming event that only carries
			// an id, is not a message.
			if strings.TrimSpace(value) == "" {
				continue
			}
			response, err := handle([]byte(value))
			if err != nil {
				return false, err
			}
			if response && stopOnResponse {
				return true, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			if data.Len()+len(value)+1 > maxFrame {
				return false, errors.New("MCP event exceeds frame limit")
			}
			data.WriteString(value)
			data.WriteByte('\n')
		case "id":
			if !strings.Contains(value, "\x00") {
				*lastID = value
			}
		case "retry":
			if ms, err := strconv.Atoi(value); err == nil && ms >= 0 {
				*retry = time.Duration(ms) * time.Millisecond
			}
		}
	}
	if errors.Is(scan.Err(), bufio.ErrTooLong) {
		return false, errors.New("MCP event exceeds frame limit")
	}
	return false, nil
}

// deliver forwards one server message to the agent and reports whether it was
// a response.
func (r *relay) deliver(data []byte) (bool, error) {
	var msg struct {
		ID     json.RawMessage `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(data, &msg); err != nil {
		return false, errors.New("upstream sent invalid JSON-RPC")
	}
	var listen bool
	r.mu.Lock()
	if len(r.initializeID) != 0 && bytes.Equal(msg.ID, r.initializeID) {
		version, err := negotiated(msg.Result)
		if err != nil {
			r.mu.Unlock()
			return false, err
		}
		if version != "" {
			r.version = version
			listen = true
		}
	}
	r.mu.Unlock()
	if err := r.write(data); err != nil {
		return false, err
	}
	if listen {
		r.startListening()
	}
	return len(msg.ID) != 0 && (len(msg.Result) != 0 || len(msg.Error) != 0), nil
}

func negotiated(result json.RawMessage) (string, error) {
	var init struct {
		ProtocolVersion string `json:"protocolVersion"`
	}
	_ = json.Unmarshal(result, &init)
	switch init.ProtocolVersion {
	case "", "2025-03-26", "2025-06-18", "2025-11-25", "2026-07-28":
		return init.ProtocolVersion, nil
	}
	return "", fatalError{fmt.Errorf("unsupported MCP protocol version %q", init.ProtocolVersion)}
}

// startListening opens the standalone GET stream once per session, for
// protocol versions that have one.
func (r *relay) startListening() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stopListen != nil || r.version == "" || r.version >= "2026-07-28" {
		return
	}
	ctx, cancel := context.WithCancel(r.ctx)
	r.stopListen = cancel
	go r.listen(ctx)
}

// reinitialize opens a new session after the server answered 404 to a request
// that carried the expired session id.
func (r *relay) reinitialize(expired string) error {
	r.reinitMu.Lock()
	defer r.reinitMu.Unlock()
	r.mu.Lock()
	current, initialize, initialized := r.session, r.initialize, r.initialized
	r.mu.Unlock()
	if current != expired {
		return nil // another request already opened a new session
	}
	if initialize == nil {
		return &upstreamError{status: 404}
	}
	var frame map[string]json.RawMessage
	if err := json.Unmarshal(initialize, &frame); err != nil {
		return err
	}
	frame["id"] = json.RawMessage(reinitializeID)
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	resp, _, err := r.request(r.ctx, "POST", data, "", true)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return responseError(resp)
	}
	var result json.RawMessage
	capture := func(msg []byte) (bool, error) {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(msg, &m) == nil && string(m.ID) == reinitializeID {
			if len(m.Error) != 0 {
				return false, &upstreamError{status: 404, rpc: m.Error}
			}
			result = m.Result
			return true, nil
		}
		return r.deliver(msg)
	}
	if isEventStream(resp) {
		var lastID string
		var retry time.Duration
		if _, err := r.events(resp.Body, true, &lastID, &retry, capture); err != nil {
			return err
		}
	} else {
		body, err := readJSON(resp)
		if err != nil {
			return err
		}
		if _, err := capture(body); err != nil {
			return err
		}
	}
	if result == nil {
		return errors.New("MCP session expired and could not be renewed")
	}
	version, err := negotiated(result)
	if err != nil {
		return err
	}
	r.mu.Lock()
	if r.stopListen != nil {
		r.stopListen()
		r.stopListen = nil
	}
	r.session = resp.Header.Get("Mcp-Session-Id")
	if version != "" {
		r.version = version
	}
	r.mu.Unlock()
	if initialized {
		resp, _, err := r.request(r.ctx, "POST", []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`), "", false)
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode >= 300 {
			return &upstreamError{status: resp.StatusCode}
		}
	}
	r.startListening()
	return nil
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
	resp, _, err := r.request(ctx, "DELETE", nil, "", false)
	if err == nil {
		resp.Body.Close()
	}
}
