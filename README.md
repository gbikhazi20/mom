# mom

One home for the config, memory and sessions of your coding agents. mom keeps
[Claude Code](https://claude.com/claude-code) and
[Codex](https://github.com/openai/codex) in sync from a single directory,
`~/.mom`, so instructions, skills, MCP servers and memories are written once
and both agents see them.

> Early and opinionated: built for one person's setup. macOS only for now
> (secrets live in Keychain; session status uses `ps` and `lsof`).

## Install

```sh
go install github.com/gbikhazi20/mom@latest
```

Requires Go 1.27 or later.

## Quick start

```sh
mom init            # dry run: shows what would be imported into ~/.mom
mom init --apply    # import your existing Claude and Codex config
mom sync            # link everything into both agents
mom doctor          # check for drift (exit 1 if something needs attention)
```

`~/.mom` is a plain directory; keeping it in git is a good idea. Anything mom
replaces is backed up to `~/.mom/.state/backups/`.

### Moving an older installation

Move mom's `instructions/`, `skills/`, `claude/`, `codex/`, `mcp/`, and
`memory/` directories from `~/.agents` to `~/.mom`. Move the old `.mom/`
directory to `~/.mom/.state/`, and move `.git/` and `.gitignore` to preserve
the config repo. Update `.gitignore` to ignore `.state/` instead of `.mom/`.
Leave `.skill-lock.json` in `~/.agents`: it belongs to Codex. If the old repo
tracked it, remove it from the new repo's index with
`git -C ~/.mom rm --cached --ignore-unmatch .skill-lock.json`.
Then run `mom sync` and `mom doctor` to repoint the agent links and MCP block.

## What it syncs

| In `~/.mom`                 | Becomes                                                          |
| ------------------------------ | ---------------------------------------------------------------- |
| `instructions/global.md`       | `~/.claude/CLAUDE.md` and `~/.codex/AGENTS.md` (symlinks)        |
| `skills/<name>/`               | a skill in both agents                                           |
| `claude/skills/<name>/`        | a Claude-only skill                                              |
| `codex/skills/<name>/`         | a Codex-only skill                                               |
| `mcp/servers.toml`             | MCP servers in `~/.claude.json` (user scope) and `~/.codex/config.toml` |
| `memory/`                      | shared memory, loaded into every session by hooks                |

If an agent's copy of something has diverged from `~/.mom`, `mom doctor`
reports it, and `mom adopt <path>` makes that copy the canonical one.

### MCP servers and secrets

```toml
[servers.context7]
url = "https://mcp.context7.com/mcp"
[servers.context7.headers]
CONTEXT7_API_KEY = "${secret:CONTEXT7_API_KEY}"

[servers.local-tool]
command = "npx"
args = ["-y", "some-mcp-server"]
only = "claude"          # optional: limit to one agent
```

Secrets are never written to `~/.mom`. Store them in Keychain with
`mom secret set NAME` and reference them as `${secret:NAME}`; `mom sync`
fills them in. `mom secret ls` shows which referenced secrets are missing.

### Shared MCP login through mom

For remote Streamable HTTP servers, mom can own the OAuth login and proxy both
agents' connections. Enable this per server in `~/.mom/mcp/servers.toml`:

```toml
[servers.linear-server]
url = "https://mcp.linear.app/mcp"
proxy = true

[servers.linear-server.oauth]
scopes = ["read"]
```

An OAuth table enables mom-owned OAuth. Omit it for public servers or servers
that use configured headers instead. Scope names are provider-specific; omit
`scopes` to use the scopes advertised by the provider.

After installing the updated binary, review and apply the configuration:

```sh
mom sync --dry-run
mom sync
mom mcp login linear-server
mom mcp status linear-server
```

`login` opens a browser. `--no-browser` prints the authorization URL instead;
the redirect must still reach this machine's loopback callback listener.
`--json` emits login events, including the authorization URL and final result.
Reconnect the MCP server in each agent after changing its configuration.

The generated entries keep their original names but launch
`/absolute/path/to/mom mcp proxy <server>` over stdio. Upstream headers, access
tokens, and refresh tokens stay with mom; they are not copied into the agents'
configuration. Native transport or authentication overrides are rejected in
proxy mode. Remove `proxy = true` and the OAuth table, then run `mom sync`, to
return to a direct connection.

Mom starts a per-user daemon on demand over a private Unix socket. Each agent
connection gets a separate upstream MCP session; only credentials and refreshes
are shared. The daemon exits after ten minutes without active requests, and
the next request from an agent starts it again. After you rebuild mom, the next
proxy or status command replaces a daemon from the older build: it stops taking
connections, lets running requests finish for up to 30 seconds, and agents
reconnect to the new daemon on their own. `mom mcp stop` does the same graceful
stop. Use `mom mcp serve` for foreground diagnostics.

Credentials live in macOS Keychain. Each configured server has one current
account; authorization is separated by server name, URL, issuer, and client ID.
Rotating a client secret keeps the login; changing scopes requires logging in
again.
Refreshes are serialized and rotated credentials are saved before use. A
connection is pinned to its login generation, so signing into another account
requires reconnecting the agents. `mom mcp logout <server>` clears mom's local
credentials; it does not revoke the provider grant or log out the agents'
independent direct connections. Reconnect agents after login or logout.

#### Providers with pre-registered clients

Linear supports dynamic registration. Providers such as Slack require you to
create or obtain an OAuth client for mom and get any required workspace
approval. Configure that client's settings, rather than copying Claude's or
Codex's refresh tokens:

```toml
[servers.slack]
url = "https://mcp.slack.com/mcp"
proxy = true

[servers.slack.oauth]
client_id = "YOUR_MOM_CLIENT_ID"
issuer = "YOUR_PROVIDER_ISSUER"
callback_port = 8765
client_secret = "${secret:SLACK_MOM_CLIENT_SECRET}"
```

Use the issuer published by the provider's authorization-server metadata.
Register `http://127.0.0.1:8765/callback` as the redirect URI. Store the client
secret with `mom secret set SLACK_MOM_CLIENT_SECRET`; omit `client_secret` for
public clients. Without a fixed `callback_port`, mom chooses an available port
for each login.

#### Replacing imported Claude connectors

Claude Code can also import connectors from claude.ai. To propose replacing one
with a mom proxy, add an explicit mapping to the existing server table, before
any nested OAuth table:

```toml
[servers.linear-server]
url = "https://mcp.linear.app/mcp"
proxy = true
replaces_claude_ai = ["claude.ai Linear"]
```

Use the exact connector display name shown by Claude Code's `/mcp` menu. Mom
does not guess mappings from similar names or fetch your cloud connector list.
This setting declares a possible duplicate to review; it is not approval to
disable it.

An interactive `mom sync` shows the exact connector rule and settings file,
then asks for approval for each connector. Approval adds an exact `serverName`
entry to `deniedMcpServers` in `~/.claude/settings.json`. This suppresses the
imported connector in terminal Claude Code across projects, while preserving
the local mom proxy and the connection in claude.ai. Desktop-delivered,
in-process connectors are outside this setting's control.
Restart Claude Code after applying a replacement and verify the entries in `/mcp`.

Mom remembers both approval and decline. Ordinary syncs maintain an approved
rule without asking again and leave declined replacements alone. Run
`mom sync --review-connectors` interactively to reconsider declined proposals.
Consent is tied to the proxy name, upstream URL, and connector display name;
new targets need new approval.

Dry runs never ask or record decisions. JSON output and noninteractive syncs
report pending approval and leave unapproved connectors untouched; an applied
sync exits with status 1 while approval is outstanding. `--force` does not
approve connector changes. Other independent sync work can still be applied.

Removing the mapping, disabling proxy mode, or making the server Codex-only
withdraws the replacement on the next sync. Mom removes only exact deny rules
it added and forgets the withdrawn consent. Pre-existing user rules and
unrelated settings remain intact. Already disabled connectors require no new
suppression and are not claimed as mom-owned. `mom doctor` reports outstanding
approval, drift in approved rules, and exact user-level name denies that block
the managed proxy; it never changes these policies.

#### Connection health and limits

`mom doctor` checks configuration drift, not live connectivity.
`mom mcp status [server] [--json]` starts the daemon if needed, initializes
a fresh connection, and discovers all tool pages. It may refresh expired OAuth
tokens, but does not invoke tools. A Keychain access failure is reported as
unavailable storage, rather than assumed to mean no login exists.
Direct servers remain agent-managed and are not probed by this command.

The proxy forwards JSON-RPC messages, including tool metadata, resources,
prompts, pagination, server requests, progress, and cancellation. It supports
Streamable HTTP with JSON and SSE responses, legacy standalone SSE listening,
and per-request protocol-version metadata. Supported negotiated versions are
`2025-03-26`, `2025-06-18`, `2025-11-25`, and `2026-07-28`. Legacy SSE transport
URLs and upstream stdio processes stay direct.

Upstream failures don't disconnect the agent. A failed request gets a JSON-RPC
error (the server's own, when it sent one) and later requests still work. Event
streams that drop are reopened, resuming with `Last-Event-ID` when the server
sends event ids. When a session expires (HTTP 404), mom opens a new one by
replaying the agent's initialize and retries the request, which the server never
processed. Mom does not otherwise replay tool requests, follow upstream MCP
redirects, or initiate browser
login from a tool call. Revoked access or insufficient scope requires an
explicit login with the appropriate configured scopes. Connections use bearer
tokens; sender-constrained token schemes are not supported.

Project-scoped MCP discovery and importing MCP definitions from agent plugins
are separate from this proxy. Only servers in mom's canonical configuration
are managed.

## Shared memory

Memories are small markdown files that both agents read and write through
`mom mem`:

```sh
mom mem add bench-flakes --type project \
  --desc "bench trials are flaky in CI" --body "..."
mom mem edit bench-flakes --append "Fixed by pinning the seed (2026-11-12)."
mom mem edit bench-flakes --replace "flaky in CI" --with "flaky in CI on arm64"
mom mem search bench flaky
mom mem ls
```

`add` only creates; `edit` changes just what you name, so agents working at
the same time don't erase each other's changes. A whole-body rewrite
(`--body`) must pass `--base <version>` from `mom mem show`, and is refused if
the memory changed since. Each edit keeps the previous version in
`~/.mom/.state/backups/`.

- **User memories** (`--user`) apply everywhere; the rest belong to the current
  git repo. Every worktree and clone of the same remote shares them.
- A **SessionStart hook** injects an index of the relevant memories into each
  new session.
- A **UserPromptSubmit hook** attaches the memories that best match each prompt,
  at most once per conversation.
- `mom mem import-claude` imports Claude Code's built-in memories.

The files live in `~/.mom/memory/user/` and
`~/.mom/memory/projects/<repo-id>/`, so plain `grep` works on them too.

## Sessions

```sh
mom sesh ls          # Claude and Codex sessions for this repo, newest first
mom sesh ls --all    # every session, everywhere
mom sesh ps          # what's running now, sessions waiting on you first
```

`mom sesh ps` shows whether each session is working, idle, or waiting for your
approval or input. Codex status comes from its local app-server daemon, and
headless `codex exec` runs are included.

Every command takes `--json`.

## Inventory

```sh
mom mcp ls       # canonical MCP servers, with transport and agent scope
mom skill ls     # canonical skills, with shared or agent-specific scope
```

Both commands also accept `--json`.

## Development

```sh
go test ./...
go build -o ~/.local/bin/mom .
```
