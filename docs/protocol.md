# Client protocol overview

The session protocol is request/response RPC over HTTPS with long polling:

1. `dwb-host` registers with the relay and receives session state.
2. The cloud-side `dwb` client joins with a short-lived join code and receives a scoped client token, or an account-key-authenticated Remote MCP client discovers a machine and opens a session.
3. The client submits one operation at a time.
4. `dwb-host` long-polls for work, applies its local permission policy, executes or asks for approval, and replies.
5. The client polls for or receives the final result.

## Authentication

Account keys (currently prefixed `dwbk_`) associate hosts and Remote MCP clients with an account. Device keys authenticate host-originated requests to the relay. Session/client tokens scope cloud-side access to one session. These credentials must be kept private and rotated after suspected disclosure.

## Operations

The protocol supports file reads and edits, shell commands, background jobs, image transfer, user messages, approvals, context exchange, liveness operations, and managed host update coordination. Capability fields allow newer clients to avoid assuming that every peer supports every operation.

## Approval semantics

The host is the local policy enforcement point. Without explicit permission flags it starts in `ask` and uses `full` as the local ceiling. An explicit `-mode` also caps the ceiling unless `-max-mode` is supplied. Requested modes above that ceiling and invalid or unknown modes are rejected.

Permission controls are distinct from relay trust: the configured relay carries control messages and is able to observe operation data. The ceiling limits accepted modes but is not end-to-end encryption or an OS sandbox.

## Context exchange

The agent may request context after joining, but `dwb-host` returns local instruction files, skill names, and handoff metadata only when the local user started it with `-share-context`. Context sharing is off by default.

## Host update protocol

Production v1.2 release builds can obtain release metadata and a platform binary from the configured HTTPS relay. The host verifies the relay-provided SHA-256, checks the candidate version, and uses guarded atomic replacement. Managed sessions stop and restart only when idle; running operations, background work, or open approvals defer the restart.

The checksum is not a publisher signature: the relay supplies both the binary and digest and is therefore the update authority. GitHub release provenance, when present, is separate and is not consumed by the v1.2 updater.

## Replay and idempotency

Requests carry operation identities. A retried request must return the prior result or remain pending rather than execute twice. Callers should treat a network timeout as unknown completion until the result endpoint resolves it.

This document is an overview, not a stable wire-format specification. Exact request structures are defined in `internal/proto` and covered by compatibility tests.
