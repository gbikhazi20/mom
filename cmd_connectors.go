package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/mom"
	"github.com/gbikhazi20/mom/internal/plan"
	"golang.org/x/term"
)

func interactiveSyncPlan(p env.Paths, force, review, asJSON bool) plan.Plan {
	pl, pending := syncPlanWithConnectorDecisions(p, force, nil, review)
	if len(pending) == 0 || asJSON || !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return pl
	}
	decisions := promptConnectorApprovals(pending, os.Stdin, os.Stdout)
	if len(decisions) == 0 {
		return pl
	}
	pl, _ = syncPlanWithConnectorDecisions(p, force, decisions, review)
	return pl
}

func promptConnectorApprovals(proposals []mom.ConnectorProposal, input io.Reader, output io.Writer) map[string]bool {
	reader := bufio.NewReader(input)
	decisions := make(map[string]bool)
	for _, proposal := range proposals {
		rule, _ := json.Marshal(map[string]string{"serverName": proposal.Connector})
		fmt.Fprintf(output, "\nProxy %q proposes adding %s to deniedMcpServers in %q.\n", proposal.Server, rule, proposal.SettingsPath)
		fmt.Fprintln(output, "This disables that imported connector in terminal Claude Code across projects. The mom proxy and the connection on claude.ai remain available.")
		for {
			if _, err := fmt.Fprint(output, "Approve this connector replacement? [y/N] "); err != nil {
				return decisions
			}
			line, err := reader.ReadString('\n')
			if err != nil {
				return decisions
			}
			switch strings.ToLower(strings.TrimSpace(line)) {
			case "y", "yes":
				decisions[proposal.ID] = true
			case "", "n", "no":
				decisions[proposal.ID] = false
			default:
				fmt.Fprintln(output, "Enter yes or no.")
				continue
			}
			break
		}
	}
	return decisions
}
