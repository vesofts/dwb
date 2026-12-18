# Security model

## Data flow

`dwb-host` makes outbound HTTPS requests to the hosted relay. The cloud-side `dwb` client sends operations to that relay, which queues them for the host and returns the result.

The relay is a trust boundary, not an end-to-end encrypted transport. File contents requested by the agent, command output, user messages, approvals, diffs, and attachments can be visible to the relay and stored in a session transcript. Do not expose a machine or account whose data you are not willing to pass through the configured relay.

## Permission modes

The safe default is `ask`:

- `plan`: analysis and read-only inspection; changes require an explicit transition.
- `ask`: reads are allowed; writes and commands require approval.
- `edits`: edits inside the selected workspace are allowed; commands and outside writes require approval.
- `full`: operations are allowed without per-operation approval.

The host enforces a local maximum. A relay or web console can request a stricter mode, but cannot silently raise the session above that locally configured maximum.

These controls are application policy, not an OS sandbox. Commands run with the operating-system permissions of the user running `dwb-host`.

## Local secrets

Account keys, device keys, update state, and other files under the dwb-host state directory are protected from ordinary remote file operations. Keep the state directory private and do not copy its contents into a workspace.

## Context sharing

Instruction files such as `CLAUDE.md` and `AGENTS.md`, installed skill names, and workspace context may be useful to an agent, but can contain sensitive information. Context sharing is disclosed and can be disabled locally.

## Updates

Unsigned relay-driven automatic updates are disabled. Install updates only from immutable, versioned GitHub Releases after verifying the signed checksum manifest and provenance. The release origin is independent from the operational relay.

## Retention and deletion

The hosted service can retain transcripts until a session or account is deleted. Consult <https://getdwb.com/privacy> for the current hosted-service policy. A self-hosted or alternative relay may have different retention behavior.

## Security contact

See [SECURITY.md](../SECURITY.md).
