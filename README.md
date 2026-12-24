# dwb — Remote MCP & Auditable Local Clients for [dwb-bridge](https://getdwb.com)

**Connect US VPS or cloud AI coding agents (Claude Code, OpenAI Codex CLI, Cursor, Windsurf, or any shell-capable agent) directly to your own Mac, Windows, Linux servers, Raspberry Pi, NAS, and OpenWrt devices — with zero file sync, zero open ports, and Web Console approvals.**

`dwb-host` is a standalone ~10 MB Go binary (no Node, no Python) that connects outbound over HTTPS to the relay. Every edit and command obeys your local permission mode (`plan`, `ask`, `edits`, `full`) and shows red-green diffs in the Web Console.

## Quick start (Remote MCP + Agent Skill in 30 seconds)

### 1. Run `dwb-host` on the target machine (local laptop, Linux VPS, Raspberry Pi, NAS)

Sign in at <https://getdwb.com/console/#start> (free for 1 device, 3 concurrent sessions), then run:

```sh
curl -fsSL https://getdwb.com/install.sh | sh
dwb-host -daemon -key wbk_YOUR_ACCOUNT_KEY -mode ask
```

### 2. Connect your AI coding agent (1 command)

**Claude Code (native Remote Streamable HTTP MCP):**
```sh
claude mcp add --transport http dwb https://getdwb.com/mcp \
  --header "Authorization: Bearer wbk_YOUR_ACCOUNT_KEY"
```

**Universal 1-command installer (CLI + Agent Skill + Claude Code / Codex / Cursor MCP):**
```sh
curl -fsSL https://getdwb.com/setup.sh | sh -s -- --key wbk_YOUR_ACCOUNT_KEY
```

**Local stdio MCP (from either `dwb` or `dwb-host`):**
```sh
dwb mcp --key wbk_YOUR_ACCOUNT_KEY
# or with dwb-host itself:
dwb-host mcp -key wbk_YOUR_ACCOUNT_KEY
dwb-host setup-agent
```

## Available MCP Tools

- **Discovery & sessions**: `dwb_devices`, `dwb_list_dir`, `dwb_open_session`
- **Files & shell**: `dwb_read`, `dwb_edit`, `dwb_write`, `dwb_bash`, `dwb_bg_wait`
- **Human-in-the-loop**: `dwb_plan`, `dwb_confirm`, `dwb_say`

## Why developers use dwb-bridge

- **US VPS Claude Code / Codex → Local Machine**: Keep Claude Code running cleanly on a US VPS while editing local repos and hitting local Docker/intranet services without `rsync`, `scp`, or reverse SSH tunnels.
- **Offload heavy agents from your laptop**: Keep heavy agent runtimes in the cloud while your laptop runs a ~10 MB Go host. Switch freely between Claude, Codex, and Cursor.
- **Lightweight Linux / ARM / MIPS ops**: Works on x86_64, arm64, armv6l (Raspberry Pi), and MIPS (OpenWrt) without installing Node or storing API keys on production boxes.

## What is open source

This repository contains:

- `dwb-host`: the local execution host + built-in `mcp`, `setup-agent`, and `skill` CLI subcommands.
- `dwb`: the agent-side CLI + stdio MCP bridge (`dwb mcp`, `dwb setup`).
- The client/host protocol and join prompt.

The hosted relay, account service, and web console are not included. `SOURCE_COMMIT` records the private monorepo snapshot from which this allowlisted client tree was exported.

## Security boundary

The safe default is `ask`: reads are allowed, while commands and writes require approval. The host enforces a locally configured maximum permission level; the relay cannot raise it silently.

Read [Security](docs/security.md), the [Threat model](docs/threat-model.md), and [Protocol](docs/protocol.md) before using `dwb-host` with sensitive machines.

## Build

```sh
go test ./...
go build -trimpath -o bin/dwb ./cmd/dwb
go build -trimpath -o bin/dwb-host ./cmd/dwb-host
```

Release artifacts are versioned, checksummed, and accompanied by provenance. See [Build verification](docs/build-verification.md).

## License

Apache License 2.0. The hosted service and proprietary UI are licensed separately.
