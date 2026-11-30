package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/mom"
)

func TestConnectorPromptRequiresExplicitAnswerPerTarget(t *testing.T) {
	proposals := []mom.ConnectorProposal{
		{ID: "linear", Server: "linear-server", Connector: "claude.ai Linear", SettingsPath: "/fake/.claude/settings.json"},
		{ID: "slack", Server: "slack", Connector: "claude.ai Slack", SettingsPath: "/fake/.claude/settings.json"},
	}
	for _, input := range []struct {
		text               string
		approved, declined int
	}{
		{"yes\n\n", 1, 1}, {"no\ny\n", 1, 1}, {"\nno\n", 0, 2}, {"", 0, 0}, {"y", 0, 0}, {"invalid\nyes\n", 1, 0},
	} {
		var output bytes.Buffer
		decisions := promptConnectorApprovals(proposals, strings.NewReader(input.text), &output)
		approved, declined := 0, 0
		for _, answer := range decisions {
			if answer {
				approved++
			} else {
				declined++
			}
		}
		if approved != input.approved || declined != input.declined {
			t.Fatalf("input %q: decisions=%+v", input.text, decisions)
		}
		if !strings.Contains(output.String(), `{"serverName":"claude.ai Linear"}`) || !strings.Contains(output.String(), "/fake/.claude/settings.json") {
			t.Fatal("prompt did not identify the exact proposed change")
		}
	}
}

func TestNoninteractiveSyncNeverSuppressesWithoutApproval(t *testing.T) {
	for _, flags := range [][]string{{}, {"--force"}, {"--json"}, {"--force", "--json"}, {"--dry-run", "--json"}} {
		p := env.ForHome(t.TempDir())
		if err := os.MkdirAll(p.SharedSkills, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p.Root, ".gitignore"), []byte(".state/\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(p.MCPFile), 0700); err != nil {
			t.Fatal(err)
		}
		config := "[servers.linear-server]\nproxy = true\nurl = \"https://mcp.linear.app/mcp\"\nreplaces_claude_ai = [\"claude.ai Linear\"]\n"
		if err := os.WriteFile(p.MCPFile, []byte(config), 0600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MOM_SECRETS_FILE", filepath.Join(p.Home, "secrets.json"))
		fake := filepath.Join(p.Home, "claude")
		if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 0\n"), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("MOM_CLAUDE_BIN", fake)
		capture, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		before := os.Stdout
		os.Stdout = writer
		code := runSync(p, flags)
		writer.Close()
		os.Stdout = before
		var output bytes.Buffer
		if _, err := output.ReadFrom(capture); err != nil {
			t.Fatal(err)
		}
		capture.Close()
		if !strings.Contains(output.String(), "approval needed") {
			t.Fatalf("pending approval not reported: %s", output.String())
		}
		if !strings.Contains(strings.Join(flags, " "), "--dry-run") && code != 1 {
			t.Fatalf("unapproved sync exit %d", code)
		}
		settings, _ := os.ReadFile(p.ClaudeSettings)
		if strings.Contains(string(settings), "claude.ai Linear") {
			t.Fatal("noninteractive sync disabled connector")
		}
		state, _ := os.ReadFile(p.StateFile)
		if strings.Contains(string(state), "claude_connector_approvals") {
			t.Fatal("noninteractive sync recorded consent")
		}
	}
}
