# Security model

## Data flow

`dwb-host` makes outbound HTTPS requests to the configured relay. The cloud-side `dwb` client or Remote MCP client sends operations to that relay, which queues them for the host and returns the result.

The relay is a trust boundary, not an end-to-end encrypted transport. Requested file contents, command output, user messages, approvals, diffs, context, and attachments can be visible to the relay and stored in a session transcript. Do not expose a machine or account whose data you are not willing to pass through the configured relay.

## Permission modes

Without permission flags, the host starts in `ask` with a local maximum of `full`:

- `plan`: analysis and read-only inspection; changes require an explicit transition.
- `ask`: reads are allowed; writes and commands require approval.
- `edits`: edits inside the selected workspace are allowed; commands and outside writes require approval.
- `full`: operations are allowed without per-operation approval.

The local maximum is a hard ceiling. An intentional Web Console permission change can move the session within that ceiling. Passing an explicit `-mode` also makes that mode the ceiling unless `-max-mode` is supplied; for example, `-mode ask` or `-max-mode ask` prevents a session from being raised above `ask`.

These controls are application policy, not an OS sandbox. Commands run with the operating-system permissions of the user running `dwb-host`.

## Local secrets

Account keys, device keys, update state, and other files under the `dwb-host` state directory are protected from ordinary remote file operations. Keep the state directory private and do not copy its contents into a workspace.

## Context sharing

Instruction files such as `CLAUDE.md` and `AGENTS.md`, installed skill names, and handoff metadata may be useful to an agent but can contain sensitive information. Automatic context sharing is disabled by default and requires the local `-share-context` flag. Shared context crosses the relay and should be reviewed like any other disclosed session data.

## Automatic host updates

Production v1.2 supports automatic `dwb-host` updates only from the session's configured HTTPS relay. For supported release builds, the host retrieves release metadata and a platform binary from that relay, rejects redirects and invalid version transitions, verifies the relay-provided SHA-256, checks the candidate's reported version, and replaces the executable atomically when installation conditions are safe.

This is **relay-authorized update trust**, not independent publisher verification. The SHA-256 and binary come from the same authority, so the hash protects against transfer corruption or mismatch but does not protect against a malicious or compromised relay serving both a binary and its matching hash. Use `-no-update` or `DWB_NO_UPDATE=1` to disable this path.

GitHub release assets may carry separate checksums, attestations, or provenance, but production v1.2's updater does not verify or depend on them. Inspect the exact GitHub release before relying on those materials; v1.2 is not claimed as a signed release.

## Retention and deletion

The hosted service can retain transcripts until a session or account is deleted. Consult <https://getdwb.com/privacy> for the current hosted-service policy. A self-hosted or alternative relay may have different retention behavior.

## Security contact

See [SECURITY.md](../SECURITY.md).
