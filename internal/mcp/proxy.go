package mcp

import (
	"fmt"
	"net"
	"net/url"
	"path/filepath"
	"strings"
)

func (s Server) ValidateProxy() error {
	if !s.Proxy {
		return nil
	}
	for _, name := range s.ReplacesClaudeAI {
		if !strings.HasPrefix(name, "claude.ai ") || strings.TrimSpace(name) != name || strings.TrimSpace(strings.TrimPrefix(name, "claude.ai ")) == "" {
			return fmt.Errorf("replaces_claude_ai requires exact claude.ai connector display names")
		}
	}
	if s.Kind() != "http" || s.Command != "" || len(s.Args) != 0 || len(s.Env) != 0 || s.Cwd != "" {
		return fmt.Errorf("proxy requires a Streamable HTTP URL without stdio settings")
	}
	u, err := url.Parse(s.URL)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" || (u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback())) {
		return fmt.Errorf("proxy URL must use HTTPS (HTTP is allowed for loopback IPs)")
	}
	if s.OAuth != nil {
		if s.OAuth.CallbackPort < 0 || s.OAuth.CallbackPort > 65535 {
			return fmt.Errorf("OAuth callback_port must be between 0 and 65535")
		}
		if s.OAuth.ClientSecret != "" && s.OAuth.ClientID == "" {
			return fmt.Errorf("OAuth client_secret requires client_id")
		}
		if s.OAuth.ClientID != "" && s.OAuth.Issuer == "" {
			return fmt.Errorf("pre-registered OAuth clients require issuer")
		}
		for h := range s.Headers {
			if strings.EqualFold(h, "Authorization") {
				return fmt.Errorf("choose OAuth or an Authorization header, not both")
			}
		}
	}
	for _, extras := range []map[string]any{s.Claude, s.Codex} {
		for key := range extras {
			switch key {
			case "type", "url", "command", "args", "env", "cwd", "headers", "http_headers", "http_headers_helper", "env_http_headers", "bearer_token_env_var", "auth", "oauth":
				return fmt.Errorf("native override %q conflicts with mom proxy ownership", key)
			}
		}
	}
	return nil
}

func ProxyEntry(name string, s Server, executable, home string) (Server, error) {
	if err := s.ValidateProxy(); err != nil {
		return Server{}, err
	}
	if !filepath.IsAbs(executable) {
		return Server{}, fmt.Errorf("mom executable must be absolute")
	}
	return Server{Command: executable, Args: []string{"mcp", "proxy", name}, Env: map[string]string{"MOM_HOME": home}, Only: s.Only, Claude: s.Claude, Codex: s.Codex}, nil
}
