# dwb — Remote MCP & Auditable Local Clients for [dwb-bridge](https://getdwb.com)

**Connect cloud or VPS-hosted AI coding agents (Claude Code, OpenAI Codex CLI, Cursor, Windsurf, or any shell-capable agent) to your own Mac, Windows, Linux servers, Raspberry Pi, NAS, and OpenWrt devices — without file sync or inbound ports, with local permission controls and Web Console visibility.**

`dwb-host` is a standalone Go binary that connects outbound over HTTPS to the relay. Operations obey the host's local permission mode (`plan`, `ask`, `edits`, or `full`), and file changes are shown as diffs in the Web Console.

## Quick start

### 1. Run `dwb-host` on the target machine

Sign in at <https://getdwb.com/console/#start>, copy the account key (it starts with `dwbk_`), then run:

```sh
curl -fsSL https://getdwb.com/install.sh | sh
dwb-host -daemon -key dwbk_YOUR_ACCOUNT_KEY
```

With no permission flags, the host starts in `ask` mode and has a local ceiling of `full`, allowing an intentional permission change from the Web Console. Passing `-mode ask` is an explicit cap as well as a starting mode; use it (or `-max-mode ask`) only when you intend to prevent the session from being raised above `ask`.

### 2. Connect the agent

#### Direct Remote MCP

Remote MCP lets an MCP client connect directly to the hosted HTTPS endpoint; no local `dwb` process is required on the agent machine. An account key enables machine discovery, directory browsing, and session creation before normal file and shell tools are used.

**Claude Code (native Streamable HTTP transport):**

```sh
claude mcp add --transport http dwb https://getdwb.com/mcp \
  --header "Authorization: Bearer dwbk_YOUR_ACCOUNT_KEY"
```

#### `setup.sh`

The agent-side setup script installs the matching `dwb` CLI when a prebuilt macOS/Linux binary is available, installs the dwb-bridge Agent Skill under the Claude, Codex, and generic agent skill directories, and configures detected Claude Code, Cursor, and Codex installations when `--key` is supplied:

```sh
curl -fsSL https://getdwb.com/setup.sh | sh -s -- --key dwbk_YOUR_ACCOUNT_KEY
```

`setup.sh` does **not** install `dwb-host`; use `install.sh` on each target machine. The equivalent built-in setup commands are `dwb setup --key ...` and `dwb-host setup-agent -key ...`.

#### Local stdio MCP

For clients that require a command-based stdio server, either binary can proxy newline-delimited JSON-RPC to the same relay MCP endpoint:

```sh
dwb mcp --key dwbk_YOUR_ACCOUNT_KEY
# or, using an explicit, environment, or previously saved host key:
dwb-host mcp -key dwbk_YOUR_ACCOUNT_KEY
```

`dwb mcp` can also use `DWB_KEY` or the scoped client token from a joined `.dwb/session.json`. Configure one of these commands as the MCP server in the agent; running it directly in a terminal waits for MCP messages on stdin.

## Available MCP tools

- **Discovery and sessions**: `dwb_devices`, `dwb_list_dir`, `dwb_open_session`
- **Files and shell**: `dwb_read`, `dwb_edit`, `dwb_write`, `dwb_bash`, `dwb_bg_wait`
- **Human in the loop**: `dwb_plan`, `dwb_confirm`, `dwb_say`

## Context sharing is opt-in

By default, `dwb-host` does not send local agent instruction files, installed skill names, or handoff metadata to the remote agent. Pass `-share-context` only when you intentionally want the session to receive that context. Review instruction files for secrets first; the shared material crosses the configured relay like other session data.

## Why developers use dwb-bridge

- **Cloud agent to local machine**: Keep Claude Code or Codex on a VPS while editing local repositories and reaching local Docker or intranet services without `rsync`, `scp`, or reverse SSH tunnels.
- **Offload agent runtimes**: Keep heavy model clients in the cloud while the target machine runs a small Go host.
- **Lightweight Linux, ARM, and MIPS operations**: Run on servers, Raspberry Pi, NAS, and OpenWrt without installing Node or storing model-provider API keys on the target.

## What is open source

This repository contains:

- `dwb-host`: the local execution host plus built-in `mcp`, `setup-agent`, and `skill` subcommands.
- `dwb`: the agent-side CLI plus stdio MCP bridge (`dwb mcp`, `dwb setup`).
- The client/host protocol and join prompt.

The hosted relay, account service, and web console are not included. `SOURCE_COMMIT` records the private monorepo snapshot from which this allowlisted client tree was exported.

## Security boundary

The configured relay is a trust boundary. It can observe relayed session data, and production v1.2 also trusts its HTTPS update metadata and downloads for automatic `dwb-host` updates. The relay-provided SHA-256 checks the downloaded binary against the relay's metadata, but is not an independent publisher signature. See [Security](docs/security.md), the [Threat model](docs/threat-model.md), [Protocol](docs/protocol.md), and [Build verification](docs/build-verification.md).

## Build

```sh
go test ./...
go vet ./...
go build -trimpath -o bin/dwb ./cmd/dwb
go build -trimpath -o bin/dwb-host ./cmd/dwb-host
```

GitHub releases may publish checksums, attestations, or provenance separately from the production updater. Inspect the assets for the exact release you use; v1.2 is not claimed here as a signed release.

## License

Apache License 2.0. The hosted service and proprietary UI are licensed separately.
