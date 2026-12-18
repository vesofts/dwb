# dwb

Auditable local clients for [dwb-bridge](https://getdwb.com).

**Let cloud coding agents work on your own machines.** `dwb-host` runs on your Mac or Linux machine and makes an outbound HTTPS connection to the relay. A shell-capable cloud agent joins with the `dwb` CLI and can use the files, tools, and network that you explicitly expose through the selected permission mode.

## What is open source

This repository contains:

- `dwb-host`: the local execution client.
- `dwb`: the CLI used inside the cloud agent runtime.
- The client/host protocol and join prompt.

The hosted relay, account service, and web console are not included. `SOURCE_COMMIT` records the private monorepo snapshot from which this allowlisted client tree was exported.

## Quick start

1. Sign in at <https://getdwb.com/console/#start> and copy your account-specific command.
2. Run the command on the machine where the work should happen.
3. Send the displayed join instruction to a cloud coding agent that can execute shell commands.

The safe default is `ask`: reads are allowed, while commands and writes require approval. The host enforces a locally configured maximum permission level; the relay cannot raise it silently.

## Security boundary

Files are not uploaded as an archive. File contents the agent reads, command output, messages, and attachments can transit the hosted relay and appear in the session transcript. HTTPS protects traffic in transit, but the hosted relay is not end-to-end encrypted and arbitrary shell access is not an OS sandbox.

Read [Security](docs/security.md), the [Threat model](docs/threat-model.md), and [Protocol](docs/protocol.md) before using dwb-host with sensitive machines.

## Build

```sh
go test ./...
go build -trimpath -o bin/dwb ./cmd/dwb
go build -trimpath -o bin/dwb-host ./cmd/dwb-host
```

Release artifacts are versioned, checksummed, and accompanied by provenance. See [Build verification](docs/build-verification.md).

## License

Apache License 2.0. The hosted service and proprietary UI are licensed separately.
