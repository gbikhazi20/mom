package mom

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/mcp"
	"github.com/gbikhazi20/mom/internal/ojson"
	"github.com/gbikhazi20/mom/internal/plan"
)

type ConnectorApproval struct {
	Server    string `json:"server"`
	Connector string `json:"connector"`
	Approved  bool   `json:"approved"`
}

type ConnectorProposal struct {
	ID           string `json:"id"`
	Server       string `json:"server"`
	Connector    string `json:"connector"`
	SettingsPath string `json:"settings_path"`
}

func connectorID(server, endpoint, connector string) string {
	b, _ := json.Marshal([]string{server, endpoint, connector})
	return fmt.Sprintf("%x", sha256.Sum256(b))
}

func connectorSettings(p env.Paths, pl *plan.Plan) (*ojson.Object, error) {
	raw, _, err := plannedJSON(pl, p.ClaudeSettings)
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	settings, err := ojson.Parse(raw)
	if err != nil {
		return nil, err
	}
	if v, ok := settings.Get("deniedMcpServers"); ok {
		if _, ok := v.([]any); !ok {
			return nil, fmt.Errorf("deniedMcpServers must be an array")
		}
	}
	return settings, nil
}

func hasConnectorDeny(rules []any, name string) bool {
	for _, value := range rules {
		rule, ok := value.(*ojson.Object)
		if !ok || len(rule.Keys) != 1 {
			continue
		}
		if v, _ := rule.Get("serverName"); v == name {
			return true
		}
	}
	return false
}

func connectorState(p env.Paths, pl *plan.Plan) (state, error) {
	raw, _, err := plannedJSON(pl, p.StateFile)
	if os.IsNotExist(err) {
		return state{}, nil
	}
	if err != nil {
		return state{}, err
	}
	var s state
	if err := json.Unmarshal(raw, &s); err != nil {
		return state{}, err
	}
	return s, nil
}

// AddConnectorPlan applies only explicitly approved connector replacements.
// Decisions are keyed by proposal ID, which binds consent to the proxy URL.
func AddConnectorPlan(p env.Paths, pl *plan.Plan, decisions map[string]bool, review bool) []ConnectorProposal {
	f, err := mcp.Load(p.MCPFile)
	if err != nil {
		pl.Problem(p.MCPFile, err.Error(), "fix servers.toml")
		return nil
	}
	if f == nil {
		return nil
	}
	s, err := connectorState(p, pl)
	if err != nil {
		pl.Problem(p.StateFile, "cannot read connector ownership: "+err.Error(), "restore a valid state file before syncing")
		return nil
	}
	before, _ := json.Marshal(s)
	settings, err := connectorSettings(p, pl)
	if err != nil {
		pl.Problem(p.ClaudeSettings, "cannot read connector settings: "+err.Error(), "fix settings.json before syncing")
		return nil
	}
	for _, server := range f.Servers {
		if server.Proxy && server.For("claude") && len(server.ReplacesClaudeAI) > 0 {
			if err := server.ValidateProxy(); err != nil {
				pl.Problem(p.MCPFile, err.Error(), "fix the proxy before replacing connectors")
				return nil
			}
		}
	}
	if s.ConnectorApprovals == nil {
		s.ConnectorApprovals = make(map[string]ConnectorApproval)
	}
	rules := settings.Arr("deniedMcpServers")
	active := map[string]bool{}
	wanted := map[string]bool{}
	owned := set(s.ConnectorDenials)
	var pending []ConnectorProposal
	for _, name := range mcp.SortedNames(f.Servers) {
		server := f.Servers[name]
		if !server.Proxy || !server.For("claude") {
			continue
		}
		for _, connector := range slices.Compact(slices.Sorted(slices.Values(server.ReplacesClaudeAI))) {
			id := connectorID(name, server.URL, connector)
			active[id] = true
			previous, remembered := s.ConnectorApprovals[id]
			if remembered && (previous.Server != name || previous.Connector != connector) {
				pl.Problem(p.StateFile, "connector approval does not match its recorded target", "restore a valid state file before syncing")
				return nil
			}
			approved, answered := decisions[id]
			if !answered && hasConnectorDeny(rules, connector) && !owned[connector] {
				continue
			}
			if !answered && remembered && (!review || previous.Approved) {
				approved = previous.Approved
				answered = true
			}
			if !answered {
				pending = append(pending, ConnectorProposal{ID: id, Server: name, Connector: connector, SettingsPath: p.ClaudeSettings})
				pl.Problem(p.ClaudeSettings, fmt.Sprintf("approval needed to disable %q in terminal Claude Code for proxy %q", connector, name), "run mom sync interactively to approve or decline")
				continue
			}
			s.ConnectorApprovals[id] = ConnectorApproval{Server: name, Connector: connector, Approved: approved}
			if approved {
				wanted[connector] = true
			}
		}
	}
	for id := range s.ConnectorApprovals {
		if !active[id] {
			delete(s.ConnectorApprovals, id)
		}
	}
	editJSON(pl, p.ClaudeSettings, func(o *ojson.Object, why *[]string) {
		rules := o.Arr("deniedMcpServers")
		for _, name := range mcp.SortedNames(owned) {
			if wanted[name] {
				continue
			}
			kept := make([]any, 0, len(rules))
			removed := false
			for _, value := range rules {
				if !removed && hasConnectorDeny([]any{value}, name) {
					removed = true
					continue
				}
				kept = append(kept, value)
			}
			if removed {
				rules = kept
				*why = append(*why, "remove mom-owned connector suppression "+name)
			}
			delete(owned, name)
		}
		for _, name := range mcp.SortedNames(wanted) {
			if hasConnectorDeny(rules, name) {
				continue
			}
			rule := ojson.NewObject()
			rule.Set("serverName", name)
			rules = append(rules, rule)
			owned[name] = true
			*why = append(*why, "disable approved duplicate "+name+" in terminal Claude Code")
		}
		if len(*why) > 0 {
			o.Set("deniedMcpServers", rules)
		}
	})
	s.ConnectorDenials = mcp.SortedNames(owned)
	after, _ := json.Marshal(s)
	if !bytes.Equal(before, after) {
		raw, _ := json.MarshalIndent(s, "", "  ")
		index := -1
		for i, a := range pl.Actions {
			if a.Path == p.StateFile && a.Op == plan.OpState {
				index = i
				break
			}
		}
		reason := "record connector decisions and mom-owned suppressions"
		if index >= 0 {
			reason = pl.Actions[index].Reason + "; " + reason
			pl.Actions = append(pl.Actions[:index], pl.Actions[index+1:]...)
		}
		pl.Add(plan.Action{Op: plan.OpState, Path: p.StateFile, Content: string(raw) + "\n", Reason: reason})
	}
	return pending
}

func ConnectorDoctor(p env.Paths) []Finding {
	var pl plan.Plan
	AddConnectorPlan(p, &pl, nil, false)
	var out []Finding
	for _, problem := range pl.Problems {
		out = append(out, Finding{LevelWarn, problem.Path, problem.Detail, problem.Fix})
	}
	for _, action := range pl.Actions {
		if action.Op == plan.OpReplace {
			out = append(out, Finding{LevelDrift, action.Path, action.Reason, "mom sync"})
		}
	}
	settings, err := connectorSettings(p, &plan.Plan{})
	if err != nil {
		return out
	}
	f, err := mcp.Load(p.MCPFile)
	if err != nil || f == nil {
		return out
	}
	for name, server := range f.Servers {
		if !server.Proxy || !server.For("claude") {
			continue
		}
		if hasConnectorDeny(settings.Arr("deniedMcpServers"), name) {
			out = append(out, Finding{LevelWarn, p.ClaudeSettings, fmt.Sprintf("managed proxy %q is blocked by deniedMcpServers", name), "review the deny rule; mom will not remove a user-owned policy"})
		}
	}
	return out
}
