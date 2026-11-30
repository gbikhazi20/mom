package mcpproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gbikhazi20/mom/internal/mcp"
	"github.com/gbikhazi20/mom/internal/secrets"
	"golang.org/x/oauth2"
)

func TestOAuthLoginRefreshRestartAndLogout(t *testing.T) {
	var refreshes atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		base := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/.well-known/oauth-protected-resource/mcp", "/.well-known/oauth-protected-resource":
			json.NewEncoder(w).Encode(map[string]any{"resource": base + "/mcp", "authorization_servers": []string{base}, "scopes_supported": []string{"read"}})
		case "/.well-known/oauth-authorization-server":
			json.NewEncoder(w).Encode(map[string]any{"issuer": base, "authorization_endpoint": base + "/authorize", "token_endpoint": base + "/token", "registration_endpoint": base + "/register", "code_challenge_methods_supported": []string{"S256"}, "token_endpoint_auth_methods_supported": []string{"none"}})
		case "/register":
			var registration map[string]any
			json.NewDecoder(r.Body).Decode(&registration)
			if registration["client_name"] != "mom" {
				t.Error("wrong OAuth client identity")
			}
			registration["client_id"] = "mom-test"
			json.NewEncoder(w).Encode(registration)
		case "/token":
			r.ParseForm()
			if r.Form.Get("grant_type") == "refresh_token" {
				refreshes.Add(1)
				if r.Form.Get("refresh_token") != "refresh-first" {
					t.Errorf("wrong refresh token %q", r.Form.Get("refresh_token"))
				}
				fmt.Fprint(w, `{"access_token":"access-second","refresh_token":"refresh-second","token_type":"Bearer","expires_in":3600}`)
			} else {
				if r.Form.Get("code_verifier") == "" || r.Form.Get("resource") != base+"/mcp" {
					t.Error("PKCE or resource binding missing")
				}
				fmt.Fprint(w, `{"access_token":"access-first","refresh_token":"refresh-first","token_type":"Bearer","expires_in":3600}`)
			}
		case "/mcp":
			if r.Header.Get("Authorization") == "Bearer access-second" {
				fmt.Fprint(w, `{"ok":true}`)
				return
			}
			w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+base+`/.well-known/oauth-protected-resource"`)
			w.WriteHeader(401)
		default:
			http.NotFound(w, r)
		}
	}))
	defer upstream.Close()
	client, endpoint, d := testDaemon(t, upstream.URL+"/mcp")
	config := fmt.Sprintf("[servers.test]\nproxy = true\nurl = %q\n[servers.test.oauth]\nscopes = [\"read\"]\n", upstream.URL+"/mcp")
	if err := os.WriteFile(d.Paths.MCPFile, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	err := Login(ctx, client, "test", func(authorizationURL string) error {
		u, err := url.Parse(authorizationURL)
		if err != nil {
			return err
		}
		if u.Query().Get("client_id") != "mom-test" || u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("scope") != "read" {
			return fmt.Errorf("invalid authorization request")
		}
		callback, _ := url.Parse(u.Query().Get("redirect_uri"))
		q := callback.Query()
		q.Set("state", "wrong")
		q.Set("code", "code")
		callback.RawQuery = q.Encode()
		response, err := http.Get(callback.String())
		if err != nil {
			return err
		}
		drainClose(response)
		if response.StatusCode != 400 {
			return fmt.Errorf("invalid state was accepted")
		}
		q.Set("state", u.Query().Get("state"))
		callback.RawQuery = q.Encode()
		response, err = http.Get(callback.String())
		if err != nil {
			return err
		}
		drainClose(response)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.server("test")
	if err != nil {
		t.Fatal(err)
	}
	key := credentialKey(d.Paths.Root, "test", s)
	raw, err := d.Store.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	var saved credentialRecord
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		t.Fatal(err)
	}
	saved.Token.Expiry = time.Now().Add(-time.Minute)
	if err := d.auth.save(key, &saved); err != nil {
		t.Fatal(err)
	}
	d.auth = newCredentials(d.Paths, d.Store)
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			response, err := client.Post(endpoint, "application/json", strings.NewReader(`{}`))
			if err != nil {
				t.Error(err)
				return
			}
			defer response.Body.Close()
			io.Copy(io.Discard, response.Body)
			if response.StatusCode != 200 {
				t.Errorf("HTTP %d", response.StatusCode)
			}
		}()
	}
	wg.Wait()
	if refreshes.Load() != 1 {
		t.Fatalf("refreshes = %d", refreshes.Load())
	}
	raw, err = d.Store.Get(key)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(raw, "refresh-second") {
		t.Fatal("rotated refresh token was not persisted")
	}
	restored := newCredentials(d.Paths, d.Store)
	grant, err := restored.grant(ctx, "test", s, "")
	if err != nil || grant.token != "access-second" {
		t.Fatalf("restored token unavailable: %v", err)
	}
	if _, err := restored.grant(ctx, "test", s, "another-login"); err == nil {
		t.Fatal("connection silently switched credentials")
	}
	if err := Logout(ctx, client, "test"); err != nil {
		t.Fatal(err)
	}
	restored = newCredentials(d.Paths, d.Store)
	if _, err := restored.grant(ctx, "test", s, ""); err == nil {
		t.Fatal("logout did not clear persisted credentials")
	}
}

func TestCredentialIdentityChangesWithServerAndClient(t *testing.T) {
	s := mcp.Server{URL: "https://example.com/mcp", OAuth: &mcp.OAuthConfig{ClientID: "first"}}
	original := credentialKey("root", "test", s)
	s.URL = "https://other.example/mcp"
	if credentialKey("root", "test", s) == original {
		t.Fatal("credentials crossed resources")
	}
	s.URL = "https://example.com/mcp"
	s.OAuth.ClientID = "second"
	if credentialKey("root", "test", s) == original {
		t.Fatal("credentials crossed client identities")
	}
}

func TestCredentialKeySurvivesSecretRotationAndScopeEdits(t *testing.T) {
	s := mcp.Server{URL: "https://example.com/mcp", OAuth: &mcp.OAuthConfig{ClientID: "c", ClientSecret: "old", Scopes: []string{"read"}, CallbackPort: 1}}
	key := credentialKey("root", "test", s)
	s.OAuth = &mcp.OAuthConfig{ClientID: "c", ClientSecret: "new", Scopes: []string{"read", "write"}, CallbackPort: 2}
	if credentialKey("root", "test", s) != key {
		t.Fatal("rotating the secret or editing scopes lost the login")
	}
}

func TestScopeChangeRequiresLogin(t *testing.T) {
	p := testPaths(t)
	store := secrets.FileStore{Path: filepath.Join(p.Home, "secrets.json")}
	s := mcp.Server{URL: "https://example.com/mcp", OAuth: &mcp.OAuthConfig{ClientID: "c", Scopes: []string{"read"}}}
	record, _ := json.Marshal(credentialRecord{
		Generation: "g",
		Config:     oauth2.Config{ClientID: "c", Endpoint: oauth2.Endpoint{TokenURL: "https://example.com/token"}},
		Token:      oauth2.Token{AccessToken: "a", Expiry: time.Now().Add(time.Hour)},
		Scopes:     []string{"read"},
	})
	if err := store.Set(credentialKey(p.Root, "test", s), string(record)); err != nil {
		t.Fatal(err)
	}
	c := newCredentials(p, store)
	ctx := context.Background()
	if got := c.status(ctx, "test", s); got != "available" {
		t.Fatalf("status %q", got)
	}
	s.OAuth.Scopes = []string{"read", "write"}
	if got := c.status(ctx, "test", s); got != "login_required" {
		t.Fatalf("status after scope change %q", got)
	}
	if _, err := c.grant(ctx, "test", s, ""); err == nil {
		t.Fatal("old token used for new scopes")
	}
}
