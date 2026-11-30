package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/gbikhazi20/mom/internal/env"
	"github.com/gbikhazi20/mom/internal/mcpproxy"
	"github.com/gbikhazi20/mom/internal/secrets"
)

const mcpUsage = `usage: mom mcp ls [--json]
       mom mcp status [server] [--check] [--json]
       mom mcp login <server> [--no-browser] [--json]
       mom mcp logout <server> [--json]
       mom mcp proxy <server>
       mom mcp serve
       mom mcp stop
`

func runMCPCommand(p env.Paths, args []string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Print(mcpUsage)
		return 0
	}
	if args[0] == "ls" {
		return runMCPInventory(p, args)
	}
	fs := flag.NewFlagSet("mcp "+args[0], flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "JSON output")
	check := fs.Bool("check", false, "connect and discover tools (does not call tools)")
	noBrowser := fs.Bool("no-browser", false, "print authorization URL without opening it")
	if err := fs.Parse(reorder(args[1:])); err != nil {
		return 2
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if args[0] == "status" {
		return mcpStatus(ctx, p, fs.Args(), *check, *asJSON)
	}
	if args[0] == "stop" {
		if fs.NArg() != 0 {
			fmt.Fprint(os.Stderr, mcpUsage)
			return 2
		}
		stop, stopCancel := context.WithTimeout(ctx, 3*time.Second)
		defer stopCancel()
		if err := mcpproxy.Stop(stop, p.MCPSocket); err != nil {
			if *asJSON {
				emit(map[string]string{"error": err.Error()})
			} else {
				fmt.Fprintln(os.Stderr, "mom:", err)
			}
			return 1
		}
		if *asJSON {
			emit(map[string]string{"status": "stopped"})
		} else {
			fmt.Println("MCP daemon stopped")
		}
		return 0
	}
	if args[0] == "serve" {
		if fs.NArg() != 0 {
			fmt.Fprint(os.Stderr, mcpUsage)
			return 2
		}
		if err := mcpproxy.NewDaemon(p, secrets.Default()).Serve(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "mom:", err)
			return 1
		}
		return 0
	}
	if args[0] != "proxy" && args[0] != "login" && args[0] != "logout" {
		fmt.Fprint(os.Stderr, mcpUsage)
		return 2
	}
	if fs.NArg() != 1 {
		fmt.Fprint(os.Stderr, mcpUsage)
		return 2
	}
	name := fs.Arg(0)
	client, err := mcpproxy.EnsureDaemon(ctx, p, momBin())
	if err == nil {
		switch args[0] {
		case "proxy":
			err = mcpproxy.Relay(ctx, client, "http://mom/mcp/"+url.PathEscape(name), os.Stdin, os.Stdout)
		case "login":
			err = mcpproxy.Login(ctx, client, name, func(u string) error {
				if *asJSON {
					emit(mcpproxy.LoginEvent{URL: u})
				} else {
					fmt.Println("Authorize mom:", u)
				}
				if !*noBrowser {
					if openErr := exec.CommandContext(ctx, "/usr/bin/open", u).Run(); openErr != nil {
						fmt.Fprintln(os.Stderr, "Open the printed URL in your browser to continue.")
					}
				}
				return nil
			})
		case "logout":
			err = mcpproxy.Logout(ctx, client, name)
		}
	}
	if err != nil {
		if args[0] != "proxy" && *asJSON {
			emit(map[string]string{"error": err.Error()})
		} else if !errors.Is(err, context.Canceled) {
			fmt.Fprintln(os.Stderr, "mom:", err)
		}
		return 1
	}
	if args[0] != "proxy" {
		if *asJSON {
			emit(map[string]string{"status": args[0] + "_complete", "server": name})
		} else {
			fmt.Printf("%s: %s complete\n", name, args[0])
		}
	}
	return 0
}

func mcpStatus(ctx context.Context, p env.Paths, args []string, check, asJSON bool) int {
	if len(args) > 1 {
		fmt.Fprint(os.Stderr, mcpUsage)
		return 2
	}
	name := ""
	if len(args) == 1 {
		name = args[0]
	}
	localCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	rows, err := mcpproxy.Statuses(localCtx, p, secrets.Default(), name)
	cancel()
	if err != nil {
		if asJSON {
			emit(map[string]string{"error": err.Error()})
		} else {
			fmt.Fprintln(os.Stderr, "mom:", err)
		}
		return 1
	}
	if check {
		for i := range rows {
			if rows[i].Mode != "proxy" || rows[i].Error != "" {
				continue
			}
			client, err := mcpproxy.EnsureDaemon(ctx, p, momBin())
			if err != nil {
				rows[i].Error = err.Error()
				continue
			}
			mcpproxy.Check(ctx, client, &rows[i])
		}
	}
	failed := false
	for _, row := range rows {
		if row.Error != "" || row.Authentication == "login_required" || row.Authentication == "storage_unavailable" {
			failed = true
		}
	}
	if asJSON {
		emit(rows)
	} else {
		tw := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "NAME\tMODE\tAUTHENTICATION\tCONNECTION\tTOOLS")
		for _, row := range rows {
			discovery := row.Discovery
			if discovery == "available" {
				discovery = fmt.Sprint(row.Tools)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", row.Name, row.Mode, row.Authentication, row.Connection, discovery)
			if row.Error != "" {
				fmt.Fprintf(tw, "  %s\n", row.Error)
			}
		}
		tw.Flush()
	}
	if failed {
		return 1
	}
	return 0
}
