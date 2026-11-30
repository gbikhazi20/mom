package mcpproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/mcp"
	"github.com/gbikhazi20/mom/internal/plan"
	"github.com/gbikhazi20/mom/internal/secrets"
)

const cleanupTimeout = 2 * time.Second
const daemonProtocol = "1"

// drainTimeout is how long a stopping daemon lets running requests finish.
var drainTimeout = 30 * time.Second

type Daemon struct {
	Paths env.Paths
	Store secrets.Store
	HTTP  *http.Client
	// Build identifies the binary this daemon runs, so EnsureDaemon can replace
	// a daemon left over from an older build.
	Build string
	auth  *credentials
	// stop starts a graceful shutdown; streams is cancelled to end the
	// standalone event streams, which never finish on their own.
	stop    func()
	streams context.Context
}

func NewDaemon(paths env.Paths, store secrets.Store) *Daemon {
	// No ResponseHeaderTimeout: a server answering with plain JSON sends no
	// headers until the tool finishes, which can take minutes. The agent owns
	// request timeouts and cancels through notifications/cancelled.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	var build string
	if exe, err := os.Executable(); err == nil {
		build = buildID(exe)
	}
	return &Daemon{Paths: paths, Store: store, HTTP: client, Build: build, auth: newCredentials(paths, store)}
}

// buildID identifies a mom binary by its resolved path's size and modification
// time, which change on every rebuild.
func buildID(executable string) string {
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	info, err := os.Stat(executable)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", info.Size(), info.ModTime().UnixNano())
}

func (d *Daemon) server(name string) (mcp.Server, error) {
	f, err := mcp.Load(d.Paths.MCPFile)
	if err != nil {
		return mcp.Server{}, err
	}
	if f == nil {
		return mcp.Server{}, errors.New("no MCP config")
	}
	s, ok := f.Servers[name]
	if !ok || !s.Proxy {
		return mcp.Server{}, errors.New("server is not configured with proxy = true")
	}
	if err := s.ValidateProxy(); err != nil {
		return mcp.Server{}, err
	}
	return s.Resolved(d.Store)
}

func (d *Daemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Host != "mom" {
		http.Error(w, "invalid local host", 403)
		return
	}
	if r.URL.Path == "/health" && r.Method == "GET" {
		_ = json.NewEncoder(w).Encode(map[string]string{"protocol": daemonProtocol, "build": d.Build})
		return
	}
	if r.URL.Path == "/stop" && r.Method == "POST" && d.stop != nil {
		w.WriteHeader(http.StatusNoContent)
		_ = http.NewResponseController(w).Flush()
		d.stop()
		return
	}
	operation, name, ok := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	if !ok || name == "" || strings.Contains(name, "/") {
		http.NotFound(w, r)
		return
	}
	s, err := d.server(name)
	if err != nil {
		http.Error(w, "invalid server configuration: "+err.Error(), 400)
		return
	}
	switch operation {
	case "login":
		if r.Method != "POST" {
			http.Error(w, "POST required", 405)
			return
		}
		d.login(w, r, name, s)
	case "logout":
		if r.Method != "POST" {
			http.Error(w, "POST required", 405)
			return
		}
		if err := d.auth.logout(r.Context(), name, s); err != nil {
			http.Error(w, "could not clear OAuth credentials", 500)
			return
		}
		w.WriteHeader(204)
	case "mcp":
		if r.Method != "GET" && r.Method != "POST" && r.Method != "DELETE" {
			http.Error(w, "unsupported method", 405)
			return
		}
		grant, err := d.auth.grant(r.Context(), name, s, r.Header.Get("X-Mom-Credential-Generation"))
		if err != nil {
			http.Error(w, "OAuth credentials unavailable; run mom mcp login "+name, 401)
			return
		}
		if r.Method == "GET" && d.streams != nil {
			ctx, cancel := context.WithCancel(r.Context())
			defer cancel()
			defer context.AfterFunc(d.streams, cancel)()
			r = r.WithContext(ctx)
		}
		target, _ := url.Parse(s.URL)
		proxy := &httputil.ReverseProxy{
			Rewrite: func(pr *httputil.ProxyRequest) {
				pr.Out.URL = target.ResolveReference(&url.URL{})
				pr.Out.Host = target.Host
				for _, h := range []string{"Authorization", "Cookie", "Origin", "Referer", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto"} {
					pr.Out.Header.Del(h)
				}
				for k, v := range s.Headers {
					pr.Out.Header.Set(k, v)
				}
				pr.Out.Header.Del("X-Mom-Credential-Generation")
				if grant.token != "" {
					pr.Out.Header.Set("Authorization", "Bearer "+grant.token)
				}
			},
			Transport:     d.HTTP.Transport,
			FlushInterval: -1,
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
				http.Error(w, "upstream connection failed; request was not replayed", 502)
			},
			ModifyResponse: func(resp *http.Response) error {
				if resp.StatusCode >= 300 && resp.StatusCode < 400 {
					return errors.New("upstream redirects are not followed")
				}
				resp.Header.Del("Set-Cookie")
				resp.Header.Set("X-Mom-Credential-Generation", grant.generation)
				return nil
			},
		}
		proxy.ServeHTTP(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (d *Daemon) Serve(ctx context.Context) error {
	retire := make(chan struct{})
	var once sync.Once
	d.stop = func() { once.Do(func() { close(retire) }) }
	streams, endStreams := context.WithCancel(context.Background())
	defer endStreams()
	d.streams = streams
	var listener net.Listener
	p := plan.Plan{}
	p.Add(plan.Action{Op: plan.OpListenUnix, Path: d.Paths.MCPSocket})
	if _, err := p.Apply(d.Paths, plan.Runtime{Listener: &listener}); err != nil {
		return err
	}
	defer listener.Close()
	var active atomic.Int64
	var last atomic.Int64
	last.Store(time.Now().Unix())
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		active.Add(1)
		defer func() { active.Add(-1); last.Store(time.Now().Unix()) }()
		d.ServeHTTP(w, r)
	})
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	served := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		defer server.Close()
		tick := time.NewTicker(time.Minute)
		defer tick.Stop()
		for {
			select {
			case <-served:
				return
			case <-ctx.Done():
				return
			case <-retire:
				// Stop taking connections first, so relays whose event streams end
				// reconnect to the daemon that replaces this one. Running requests
				// get drainTimeout to finish.
				listener.Close()
				endStreams()
				drain, cancel := context.WithTimeout(context.Background(), drainTimeout)
				_ = server.Shutdown(drain)
				cancel()
				return
			case <-tick.C:
				if active.Load() == 0 && time.Now().Unix()-last.Load() > 600 {
					return
				}
			}
		}
	}()
	err := server.Serve(listener)
	close(served)
	<-stopped
	if errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
		return nil
	}
	return err
}

func LocalClient(socket string) *http.Client {
	return &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", socket)
		},
	}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// EnsureDaemon returns a client for a running daemon built from executable,
// starting one if needed. A daemon from another build is stopped gracefully and
// replaced; its running requests finish while relays reconnect to the new one.
func EnsureDaemon(ctx context.Context, paths env.Paths, executable string) (*http.Client, error) {
	client := LocalClient(paths.MCPSocket)
	want := buildID(executable)
	health := func() (reachable, current bool) {
		probe, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(probe, "GET", "http://mom/health", nil)
		resp, err := client.Do(req)
		if err != nil {
			return false, false
		}
		defer resp.Body.Close()
		var health struct {
			Protocol string `json:"protocol"`
			Build    string `json:"build"`
		}
		if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&health) != nil {
			return true, false
		}
		return true, health.Protocol == daemonProtocol && (want == "" || health.Build == want)
	}
	reachable, current := health()
	if current {
		return client, nil
	}
	if reachable {
		_ = Stop(ctx, paths.MCPSocket)
		for range 40 {
			if reachable, _ := health(); !reachable {
				break
			}
			if !sleep(ctx, 50*time.Millisecond) {
				return nil, ctx.Err()
			}
		}
	}
	start := func() (<-chan struct{}, error) {
		cmd := exec.Command(executable, "mcp", "serve")
		cmd.Env = append(os.Environ(), "MOM_HOME="+paths.Home)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			return nil, fmt.Errorf("start MCP daemon: %w", err)
		}
		exited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(exited) }()
		return exited, nil
	}
	exited, err := start()
	if err != nil {
		return nil, err
	}
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, errors.New("MCP daemon did not start; run mom mcp serve to inspect the error")
		case <-exited:
			// A stopping daemon removes its socket before releasing its lock, so
			// a daemon started in between exits at once. Start it again.
			if _, current := health(); current {
				return client, nil
			}
			if !sleep(ctx, 100*time.Millisecond) {
				return nil, ctx.Err()
			}
			if exited, err = start(); err != nil {
				return nil, err
			}
		case <-tick.C:
			if _, current := health(); current {
				return client, nil
			}
		}
	}
}

func localRequest(ctx context.Context, client *http.Client, method, operation, name string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, "http://mom/"+operation+"/"+url.PathEscape(name), nil)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func Logout(ctx context.Context, client *http.Client, name string) error {
	resp, err := localRequest(ctx, client, "POST", "logout", name)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 204 {
		return errors.New("could not clear OAuth credentials")
	}
	return nil
}

func drainClose(resp *http.Response) {
	if resp != nil {
		_ = resp.Body.Close()
	}
}

func Stop(ctx context.Context, socket string) error {
	client := LocalClient(socket)
	defer client.CloseIdleConnections()
	req, _ := http.NewRequestWithContext(ctx, "POST", "http://mom/stop", nil)
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("MCP daemon is not reachable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return errors.New("could not stop MCP daemon")
	}
	return nil
}
