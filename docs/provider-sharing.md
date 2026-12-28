# Provider sharing

One Alma lends its Claude Code to another over the LAN or Tailscale. On the
borrowing computer it is a provider like any other. Claude Code itself runs on
the lender, with the lender's sign-in; files, commands, Skills, MCP servers and
approvals stay on the borrower. There is no relay, and nothing is reachable while sharing is off.

A shared provider works in projects on the borrower's own computer, not in one
on an SSH host. Only providers of type `acp` whose command is `claude-code-acp` can be shared.

## Using it

1. Lender: Settings > Providers > Claude Code > **Share**, turn it on, choose
   **Invite**, pick the models, and send the link. A link works once, for 24
   hours.
2. Borrower: Settings > Providers > **+** > **Use a shared provider**, paste
   the link.
3. The lender can pause or remove a member at any time; a running chat stops.
   Turning the provider off stops it too, and deleting it removes its members.

Both computers need an Alma that has this feature. A signed release passes the
macOS firewall by itself; a build of your own has to be allowed there once. On
Windows and Linux the lender's firewall has to let Alma in on TCP port 23017.

## What runs where

| | Computer |
|---|---|
| Claude Code, its sign-in and usage | lender |
| Files, search, shell commands, approvals | borrower |
| Skills and the project's instructions | borrower: Claude reads them there, and what a Skill runs, runs there |
| MCP servers, on stdio or at an address | borrower: started or connected to there, and every call is asked about there |

The lender's own Skills, MCP servers and settings are not used. Of an MCP
server the lender gets its name and its tools, never its command, address,
environment or keys. Only tools are passed on, not resources or prompts.

## Pieces

| Where | What |
|---|---|
| `server-go/internal/providershare/host.go` | the lender's listener: who may connect, invites, members, limits |
| `…/session.go`, `profile.go`, `mcp.go`, `tools.go` | one Claude Code per chat, its options, and the MCP servers it gets: `project` for files and commands, and one for each of the borrower's, all of them forwarding |
| `…/bridge.go`, `executor.go`, `facts.go` | the borrower: an ACP agent to its own Alma (`alma-server share-bridge <file>`), running the tools and asking first |
| `…/servers.go`, `mcpclient/dial.go` | the borrower's own MCP servers |
| `…/identity.go` | the lender's certificate, the client that accepts no other, and the limits on connections |
| `…/link.go` | the numbered, resumable connection between the two |
| `…/store.go` | `<DataDir>/share/`, private files: the lender's state and key, and the shares joined; tokens and invite codes are kept as hashes on the lender |
| `server-go/internal/server/provider_share.go` | `/api/provider-share…`, for the lender's own Alma only |
| `desktop-native/internal/app/settings_providers_share.go` | the settings page |

## Rules to keep

- **The two computers never exchange raw ACP.** The lender builds every
  session option itself, so a borrower cannot pass a command, a folder, an
  environment or an MCP server to the lender.
- **Claude Code's own file and shell tools are off on the lender.** So are its
  settings, hooks, CLAUDE.md files, memory, skills, subagents and web tools.
  The project's instructions come from the borrower.
- **The borrower decides permissions**, with its own approval setting. A
  standalone `alma-server` approves by itself unless `ALMA_TOOL_APPROVAL=ask`.
- **A borrower talks to one computer only.** The connection is TLS with a
  certificate the lender made itself; the link carries its fingerprint. An
  address is not an identity: on the next network it is somebody else's.
- **What the lender asks for is judged on the borrower**, from its own
  arguments: links are followed first, a pattern is never an option of a
  program, and nothing starts outside a turn or after Stop.
- **A lost connection must not run a tool twice.** Messages are numbered and
  kept until confirmed; a chat waits three minutes for its other side.
- **A borrower's MCP server is run by the borrower.** One that does not start is
  left out and Claude is told; the chat goes on. When a chat gets servers later,
  Alma opens it again in the same connection and the lender starts a new Claude
  Code for it.
- **No MCP server may be named `workspace`.** Claude Code reserves that
  name and drops the server with only a debug line, and the first turn then
  runs without tools. A turn waits for `tools/list` for the same reason.
- The listener takes private, link-local and Tailscale (100.64.0.0/10)
  addresses only, and refuses anything a proxy or Funnel passed on.

## What each side should know

- The conversation passes through the lender's computer, and usage counts
  against the lender's account. Whether a subscription may be used this way is
  between its owner and Anthropic.
- While a turn runs, reading and searching in the project is not asked about, so
  the lender's computer can see any file in it. What an MCP server answers
  passes through it too.
- The lender's session folder is in Claude Code's own environment text, so the
  borrower can learn that path, which has the lender's user name in it.
