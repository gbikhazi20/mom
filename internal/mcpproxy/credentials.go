package mcpproxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/mcp"
	"github.com/gbikhazi20/mom/internal/plan"
	"github.com/gbikhazi20/mom/internal/secrets"
	"golang.org/x/oauth2"
)

type credentialRecord struct {
	Generation string        `json:"generation"`
	Config     oauth2.Config `json:"config"`
	Token      oauth2.Token  `json:"token"`
}

type credentialEntry struct {
	lock          chan struct{}
	record        *credentialRecord
	loaded, dirty bool
}

func (e *credentialEntry) acquire(ctx context.Context) error {
	select {
	case e.lock <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (e *credentialEntry) release() { <-e.lock }

type credentials struct {
	paths   env.Paths
	store   secrets.Store
	client  *http.Client
	mu      sync.Mutex
	entries map[string]*credentialEntry
}

func newCredentials(paths env.Paths, store secrets.Store) *credentials {
	return &credentials{paths: paths, store: store, client: &http.Client{Timeout: 45e9, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}, entries: make(map[string]*credentialEntry)}
}

func credentialKey(name string, s mcp.Server) string {
	b, _ := json.Marshal(struct {
		Name, URL string
		OAuth     *mcp.OAuthConfig
	}{name, s.URL, s.OAuth})
	return fmt.Sprintf("mcp-oauth-%x", sha256.Sum256(b))
}

func (c *credentials) entry(key string) *credentialEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[key] == nil {
		c.entries[key] = &credentialEntry{lock: make(chan struct{}, 1)}
	}
	return c.entries[key]
}

func (c *credentials) load(key string, e *credentialEntry) error {
	if e.loaded {
		return nil
	}
	raw, err := c.store.Get(key)
	if errors.Is(err, secrets.ErrNotFound) {
		e.loaded = true
		return nil
	}
	if err != nil {
		return errors.New("credential storage unavailable")
	}
	if raw == "" {
		e.loaded = true
		return nil
	}
	var record credentialRecord
	if json.Unmarshal([]byte(raw), &record) != nil || record.Config.ClientID == "" || record.Config.Endpoint.TokenURL == "" || record.Token.AccessToken == "" {
		return errors.New("invalid saved OAuth credentials; log in again")
	}
	e.record = &record
	e.loaded = true
	return nil
}

func (c *credentials) save(key string, record *credentialRecord) error {
	value := ""
	if record != nil {
		b, err := json.Marshal(record)
		if err != nil {
			return err
		}
		value = string(b)
	}
	p := plan.Plan{}
	p.Add(plan.Action{Op: plan.OpSecretSet, Path: key, Content: value})
	_, err := p.Apply(c.paths, plan.Runtime{Secrets: c.store})
	if err != nil {
		return errors.New("could not persist OAuth credentials in secure storage")
	}
	return nil
}

type grant struct{ token, generation string }

func (c *credentials) token(ctx context.Context, name string, s mcp.Server) (string, error) {
	g, err := c.grant(ctx, name, s, "")
	return g.token, err
}

func (c *credentials) grant(ctx context.Context, name string, s mcp.Server, expected string) (grant, error) {
	if s.OAuth == nil {
		return grant{}, nil
	}
	key := credentialKey(name, s)
	e := c.entry(key)
	if err := e.acquire(ctx); err != nil {
		return grant{}, err
	}
	defer e.release()
	if err := c.load(key, e); err != nil {
		return grant{}, err
	}
	if e.record == nil {
		return grant{}, errors.New("login required")
	}
	if e.dirty {
		if err := c.save(key, e.record); err != nil {
			return grant{}, err
		}
		e.dirty = false
	}
	if e.record.Generation == "" {
		e.record.Generation = rand.Text()
		e.dirty = true
	}
	if expected != "" && expected != e.record.Generation {
		return grant{}, errors.New("OAuth account changed; reconnect the agent")
	}
	if e.record.Token.Valid() {
		return grant{e.record.Token.AccessToken, e.record.Generation}, nil
	}
	ctx = context.WithValue(ctx, oauth2.HTTPClient, c.client)
	token, err := e.record.Config.TokenSource(ctx, &e.record.Token).Token()
	if err != nil {
		return grant{}, errors.New("OAuth refresh failed; log in again or check connectivity")
	}
	e.record.Token = *token
	e.dirty = true
	if err := c.save(key, e.record); err != nil {
		return grant{}, err
	}
	e.dirty = false
	return grant{token.AccessToken, e.record.Generation}, nil
}

func (c *credentials) logout(ctx context.Context, name string, s mcp.Server) error {
	if s.OAuth == nil {
		return errors.New("server does not use mom OAuth")
	}
	key := credentialKey(name, s)
	e := c.entry(key)
	if err := e.acquire(ctx); err != nil {
		return err
	}
	defer e.release()
	if err := c.save(key, nil); err != nil {
		return err
	}
	e.loaded = true
	e.record = nil
	e.dirty = false
	return nil
}

func (c *credentials) status(ctx context.Context, name string, s mcp.Server) string {
	if s.OAuth == nil {
		return "not_required"
	}
	key := credentialKey(name, s)
	e := c.entry(key)
	if err := e.acquire(ctx); err != nil {
		return "busy"
	}
	defer e.release()
	if err := c.load(key, e); err != nil {
		return "storage_unavailable"
	}
	if e.dirty {
		return "storage_unavailable"
	}
	if e.record == nil {
		return "login_required"
	}
	if e.record.Token.Valid() {
		return "available"
	}
	if e.record.Token.RefreshToken != "" {
		return "refresh_required"
	}
	return "login_required"
}
