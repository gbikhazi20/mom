package mom

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/plan"
)

const connectorConfig = `[servers.linear-server]
proxy = true
url = "https://mcp.linear.app/mcp"
replaces_claude_ai = ["claude.ai Linear"]
`

func connectorFixture(t *testing.T) env.Paths {
	t.Helper()
	p := env.ForHome(t.TempDir())
	write(t, p.MCPFile, connectorConfig)
	write(t, p.ClaudeSettings, `{"theme":"dark","deniedMcpServers":[{"serverName":"unrelated"}]}`)
	return p
}

func connectorPlan(t *testing.T, p env.Paths, decisions map[string]bool, review bool) (plan.Plan, []ConnectorProposal) {
	t.Helper()
	var pl plan.Plan
	pending := AddConnectorPlan(p, &pl, decisions, review)
	return pl, pending
}

func connectorDenied(t *testing.T, p env.Paths, name string) bool {
	t.Helper()
	o, err := connectorSettings(p, &plan.Plan{})
	if err != nil {
		t.Fatal(err)
	}
	return hasConnectorDeny(o.Arr("deniedMcpServers"), name)
}

func TestConnectorSuppressionRequiresAndRemembersApproval(t *testing.T) {
	p := connectorFixture(t)
	pl, pending := connectorPlan(t, p, nil, false)
	if len(pending) != 1 || len(pl.Actions) != 0 || len(pl.Problems) != 1 {
		t.Fatalf("unapproved proposal: %+v %+v", pl, pending)
	}
	if connectorDenied(t, p, "claude.ai Linear") {
		t.Fatal("connector disabled without consent")
	}
	pl, pending = connectorPlan(t, p, map[string]bool{pending[0].ID: true}, false)
	if len(pending) != 0 || len(pl.Problems) != 0 {
		t.Fatalf("approved proposal: %+v", pl)
	}
	mustApply(t, p, pl)
	if !connectorDenied(t, p, "claude.ai Linear") || !connectorDenied(t, p, "unrelated") {
		t.Fatal("approved rule missing or unrelated policy lost")
	}
	state, err := loadState(p)
	if err != nil || len(state.ConnectorApprovals) != 1 || !reflect.DeepEqual(state.ConnectorDenials, []string{"claude.ai Linear"}) {
		t.Fatalf("ownership not recorded: %+v %v", state, err)
	}
	pl, pending = connectorPlan(t, p, nil, false)
	if len(pending) != 0 || len(pl.Actions) != 0 {
		t.Fatalf("approval not remembered: %+v %+v", pl, pending)
	}
	pl, pending = connectorPlan(t, p, nil, true)
	if len(pending) != 0 || len(pl.Actions) != 0 {
		t.Fatal("review re-requested an approved connector")
	}
}

func TestConnectorDeclineIsRememberedAndCanBeReviewed(t *testing.T) {
	p := connectorFixture(t)
	_, pending := connectorPlan(t, p, nil, false)
	id := pending[0].ID
	pl, pending := connectorPlan(t, p, map[string]bool{id: false}, false)
	if len(pending) != 0 {
		t.Fatal("decline left an unanswered proposal")
	}
	mustApply(t, p, pl)
	if connectorDenied(t, p, "claude.ai Linear") {
		t.Fatal("declined connector was suppressed")
	}
	pl, pending = connectorPlan(t, p, nil, false)
	if len(pending) != 0 || len(pl.Actions) != 0 {
		t.Fatal("decline was not remembered")
	}
	_, pending = connectorPlan(t, p, nil, true)
	if len(pending) != 1 || pending[0].ID != id {
		t.Fatal("declined proposal could not be reviewed")
	}
	pl, _ = connectorPlan(t, p, map[string]bool{id: true}, true)
	mustApply(t, p, pl)
	if !connectorDenied(t, p, "claude.ai Linear") {
		t.Fatal("review approval did not suppress connector")
	}
}

func TestConnectorRollbackRemovesOnlyMomOwnedRules(t *testing.T) {
	for _, preexisting := range []bool{false, true} {
		t.Run(map[bool]string{false: "mom-owned", true: "user-owned"}[preexisting], func(t *testing.T) {
			p := connectorFixture(t)
			if preexisting {
				write(t, p.ClaudeSettings, `{"theme":"dark","deniedMcpServers":[{"serverName":"claude.ai Linear"},{"serverName":"unrelated"}]}`)
			}
			pl, pending := connectorPlan(t, p, nil, false)
			if preexisting {
				if len(pending) != 0 {
					t.Fatal("approval requested for an existing user rule")
				}
			} else {
				pl, _ = connectorPlan(t, p, map[string]bool{pending[0].ID: true}, false)
			}
			mustApply(t, p, pl)
			write(t, p.MCPFile, strings.Replace(connectorConfig, "proxy = true", "proxy = false", 1))
			pl, _ = connectorPlan(t, p, nil, false)
			mustApply(t, p, pl)
			if connectorDenied(t, p, "claude.ai Linear") != preexisting || !connectorDenied(t, p, "unrelated") {
				t.Fatal("rollback changed a user-owned rule")
			}
			state, err := loadState(p)
			if err != nil || len(state.ConnectorApprovals) != 0 || len(state.ConnectorDenials) != 0 {
				t.Fatalf("stale approval retained: %+v %v", state, err)
			}
			write(t, p.MCPFile, connectorConfig)
			_, pending = connectorPlan(t, p, nil, false)
			if !preexisting && len(pending) != 1 {
				t.Fatal("re-enabling replacement reused withdrawn consent")
			}
		})
	}
}

func TestConnectorApprovalIsBoundToProxyAndIndividualTarget(t *testing.T) {
	p := connectorFixture(t)
	_, pending := connectorPlan(t, p, nil, false)
	oldID := pending[0].ID
	pl, _ := connectorPlan(t, p, map[string]bool{oldID: true}, false)
	mustApply(t, p, pl)
	write(t, p.MCPFile, strings.Replace(connectorConfig, "https://mcp.linear.app/mcp", "https://another.example/mcp", 1))
	pl, pending = connectorPlan(t, p, map[string]bool{oldID: true}, false)
	if len(pending) != 1 || pending[0].ID == oldID {
		t.Fatal("approval crossed proxy URLs")
	}
	mustApply(t, p, pl)
	if connectorDenied(t, p, "claude.ai Linear") {
		t.Fatal("new route reused old approval")
	}
	write(t, p.MCPFile, strings.Replace(connectorConfig, `["claude.ai Linear"]`, `["claude.ai Linear", "claude.ai Slack"]`, 1))
	_, pending = connectorPlan(t, p, nil, false)
	if len(pending) != 2 {
		t.Fatalf("expected individual approvals: %+v", pending)
	}
	pl, pending = connectorPlan(t, p, map[string]bool{pending[0].ID: true}, false)
	if len(pending) != 1 {
		t.Fatal("approving one connector approved another")
	}
	mustApply(t, p, pl)
	if connectorDenied(t, p, "claude.ai Slack") {
		t.Fatal("unanswered connector was suppressed")
	}
}

func TestConnectorEditsComposeWithMemoryHooksAndMCPState(t *testing.T) {
	e := mcpFixture(t)
	e.initAndSync(t)
	write(t, e.p.MCPFile, connectorConfig)
	_, pending := connectorPlan(t, e.p, nil, false)
	pl := MCPSyncPlan(e.p, e.store, testMomBin)
	pl.Extend(IntegrationPlan(e.p, "/usr/local/bin/mom"))
	AddConnectorPlan(e.p, &pl, map[string]bool{pending[0].ID: true}, false)
	settingsWrites, stateWrites := 0, 0
	for _, action := range pl.Actions {
		if action.Path == e.p.ClaudeSettings {
			settingsWrites++
		}
		if action.Path == e.p.StateFile {
			stateWrites++
		}
	}
	if settingsWrites != 1 || stateWrites != 1 {
		t.Fatalf("competing writes: settings=%d state=%d", settingsWrites, stateWrites)
	}
	e.apply(t, pl)
	o, err := connectorSettings(e.p, &plan.Plan{})
	if err != nil {
		t.Fatal(err)
	}
	if len(o.Obj("hooks").Arr("SessionStart")) == 0 || !hasConnectorDeny(o.Arr("deniedMcpServers"), "claude.ai Linear") {
		t.Fatal("memory hooks or connector rule overwritten")
	}
	state, err := loadState(e.p)
	if err != nil || !reflect.DeepEqual(state.ClaudeMCP, []string{"linear-server"}) || len(state.ConnectorApprovals) != 1 {
		t.Fatalf("MCP state overwritten: %+v %v", state, err)
	}
	write(t, e.p.MCPFile, connectorConfig+"\n[servers.other]\nurl = \"https://example.com/mcp\"\n")
	e.apply(t, MCPSyncPlan(e.p, e.store, testMomBin))
	state, err = loadState(e.p)
	if err != nil || len(state.ConnectorApprovals) != 1 || len(state.ConnectorDenials) != 1 {
		t.Fatal("later MCP sync discarded connector ownership")
	}
}

func TestConnectorPlanRefusesInvalidSettingsOrOwnership(t *testing.T) {
	for _, bad := range []string{"settings", "state"} {
		t.Run(bad, func(t *testing.T) {
			p := connectorFixture(t)
			if bad == "settings" {
				write(t, p.ClaudeSettings, `{"deniedMcpServers":"keep"}`)
			} else {
				write(t, p.StateFile, `{broken`)
			}
			pl, pending := connectorPlan(t, p, nil, false)
			if len(pl.Problems) == 0 || len(pl.Actions) != 0 || len(pending) != 0 {
				t.Fatalf("invalid ownership/settings changed: %+v", pl)
			}
		})
	}
}

func TestConnectorDoctorReportsPendingApprovalAndProxyBlock(t *testing.T) {
	p := connectorFixture(t)
	findings := ConnectorDoctor(p)
	raw, _ := json.Marshal(findings)
	if !strings.Contains(string(raw), "approval needed") {
		t.Fatal("doctor omitted pending consent")
	}
	write(t, p.ClaudeSettings, `{"deniedMcpServers":[{"serverName":"linear-server"}]}`)
	findings = ConnectorDoctor(p)
	raw, _ = json.Marshal(findings)
	if !strings.Contains(string(raw), "blocked by deniedMcpServers") {
		t.Fatal("doctor omitted blocked proxy")
	}
	before, err := os.ReadFile(p.ClaudeSettings)
	if err != nil {
		t.Fatal(err)
	}
	ConnectorDoctor(p)
	after, _ := os.ReadFile(p.ClaudeSettings)
	if string(before) != string(after) {
		t.Fatal("doctor changed settings")
	}
}

func TestConnectorRollbackPreservesLaterIdenticalUserRule(t *testing.T) {
	p := connectorFixture(t)
	_, pending := connectorPlan(t, p, nil, false)
	pl, _ := connectorPlan(t, p, map[string]bool{pending[0].ID: true}, false)
	mustApply(t, p, pl)
	write(t, p.ClaudeSettings, `{"deniedMcpServers":[{"serverName":"claude.ai Linear"},{"serverName":"claude.ai Linear"}]}`)
	write(t, p.MCPFile, "[servers.other]\nurl = \"https://example.com/mcp\"\n")
	pl, _ = connectorPlan(t, p, nil, false)
	mustApply(t, p, pl)
	settings, err := connectorSettings(p, &plan.Plan{})
	if err != nil {
		t.Fatal(err)
	}
	if len(settings.Arr("deniedMcpServers")) != 1 || !hasConnectorDeny(settings.Arr("deniedMcpServers"), "claude.ai Linear") {
		t.Fatal("rollback removed both mom's rule and the later user rule")
	}
}
