package mcpproxy

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gbikhazi20/mom/internal/mcp"
	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/oauthex"
	"golang.org/x/oauth2"
)

type LoginEvent struct {
	URL    string `json:"url,omitempty"`
	Status string `json:"status,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (d *Daemon) login(w http.ResponseWriter, r *http.Request, name string, s mcp.Server) {
	w.Header().Set("Content-Type", "application/x-ndjson")
	send := func(event LoginEvent) error {
		if err := json.NewEncoder(w).Encode(event); err != nil {
			return err
		}
		return http.NewResponseController(w).Flush()
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Minute)
	defer cancel()
	err := d.auth.login(ctx, name, s, func(u string) error { return send(LoginEvent{URL: u}) })
	if err != nil {
		_ = send(LoginEvent{Error: err.Error()})
		return
	}
	_ = send(LoginEvent{Status: "authenticated"})
}

func (c *credentials) login(ctx context.Context, name string, s mcp.Server, showURL func(string) error) error {
	if s.OAuth == nil {
		return errors.New("configure [servers.<name>.oauth] to enable mom-owned OAuth")
	}
	key := credentialKey(c.paths.Root, name, s)
	entry := c.entry(key)
	if err := entry.acquire(ctx); err != nil {
		return err
	}
	defer entry.release()
	listener, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(s.OAuth.CallbackPort))
	if err != nil {
		return errors.New("could not bind OAuth callback port")
	}
	defer listener.Close()
	callback := "http://" + listener.Addr().String() + "/callback"
	var persistenceError error
	cfg := &auth.AuthorizationCodeHandlerConfig{
		RedirectURL:         callback,
		RequestRefreshToken: true,
		Client:              c.client,
		AuthorizationCodeFetcher: func(ctx context.Context, args *auth.AuthorizationArgs) (*auth.AuthorizationResult, error) {
			return fetchCode(ctx, listener, args.URL, showURL)
		},
		NewTokenSource: func(ctx context.Context, cfg *oauth2.Config, token *oauth2.Token) (oauth2.TokenSource, error) {
			record := &credentialRecord{Generation: rand.Text(), Config: *cfg, Token: *token, Scopes: slices.Clone(s.OAuth.Scopes)}
			if err := c.save(key, record); err != nil {
				persistenceError = err
				return nil, err
			}
			entry.record = record
			entry.loaded = true
			entry.dirty = false
			return oauth2.StaticTokenSource(token), nil
		},
	}
	if len(s.OAuth.Scopes) > 0 {
		cfg.ScopeFilter = func([]string) []string { return append([]string{}, s.OAuth.Scopes...) }
	}
	if s.OAuth.ClientID != "" {
		cfg.PreregisteredClient = &oauthex.ClientCredentials{ClientID: s.OAuth.ClientID, Issuer: s.OAuth.Issuer}
		if s.OAuth.ClientSecret != "" {
			cfg.PreregisteredClient.ClientSecretAuth = &oauthex.ClientSecretAuth{ClientSecret: s.OAuth.ClientSecret}
		}
	} else {
		cfg.DynamicClientRegistrationConfig = &auth.DynamicClientRegistrationConfig{Metadata: &oauthex.ClientRegistrationMetadata{
			ClientName: "mom", RedirectURIs: []string{callback}, GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"}, TokenEndpointAuthMethod: "none",
		}}
	}
	handler, err := auth.NewAuthorizationCodeHandler(cfg)
	if err != nil {
		return errors.New("invalid mom OAuth client configuration")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", s.URL, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"mom","version":"1"}}}`))
	if err != nil {
		return err
	}
	for k, v := range s.Headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return errors.New("could not reach MCP server for OAuth discovery")
	}
	defer drainClose(resp)
	if resp.StatusCode != 401 && resp.StatusCode != 403 {
		return errors.New("MCP server did not return an OAuth challenge; verify its URL and authentication settings")
	}
	if err := handler.Authorize(ctx, req, resp); err != nil {
		if persistenceError != nil {
			return persistenceError
		}
		return errors.New("OAuth login failed; check registration, issuer, scopes, callback port, and workspace approval")
	}
	if entry.record == nil {
		return errors.New("OAuth authorization did not produce credentials")
	}
	return nil
}

func fetchCode(ctx context.Context, listener net.Listener, authorizationURL string, showURL func(string) error) (*auth.AuthorizationResult, error) {
	u, err := url.Parse(authorizationURL)
	if err != nil || (u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return nil, errors.New("invalid OAuth authorization URL")
	}
	expected := u.Query().Get("state")
	if expected == "" {
		return nil, errors.New("OAuth authorization state is missing")
	}
	type result struct {
		value *auth.AuthorizationResult
		err   error
	}
	received := make(chan result, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("/callback", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			http.Error(w, "GET required", 405)
			return
		}
		q := r.URL.Query()
		if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(expected)) != 1 {
			http.Error(w, "invalid OAuth state", 400)
			return
		}
		var value result
		if q.Get("error") != "" {
			value.err = errors.New("authorization was declined")
		} else if q.Get("code") == "" {
			http.Error(w, "authorization code missing", 400)
			return
		} else {
			value.value = &auth.AuthorizationResult{Code: q.Get("code"), State: q.Get("state"), Iss: q.Get("iss")}
		}
		select {
		case received <- value:
			fmt.Fprintln(w, "Authorization received. Return to your terminal.")
		default:
			http.Error(w, "callback already received", 409)
		}
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	defer func() {
		shutdown, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cancel()
		_ = server.Shutdown(shutdown)
		_ = server.Close()
	}()
	if err := showURL(authorizationURL); err != nil {
		return nil, err
	}
	select {
	case value := <-received:
		return value.value, value.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func Login(ctx context.Context, client *http.Client, name string, showURL func(string) error) error {
	resp, err := localRequest(ctx, client, "POST", "login", name)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("could not start OAuth login; check server configuration")
	}
	decoder := json.NewDecoder(resp.Body)
	for {
		var event LoginEvent
		if err := decoder.Decode(&event); err != nil {
			return errors.New("OAuth login connection ended before completion")
		}
		if event.Error != "" {
			return errors.New(event.Error)
		}
		if event.URL != "" {
			if err := showURL(event.URL); err != nil {
				return err
			}
		}
		if event.Status == "authenticated" {
			return nil
		}
	}
}
