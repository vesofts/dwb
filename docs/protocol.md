# Client protocol overview

The protocol is request/response RPC over HTTPS with long polling:

1. `dwb-host` registers a session with the relay and receives session state.
2. The cloud-side `dwb` client joins with a short-lived join code and receives a scoped client token.
3. `dwb` submits one operation at a time.
4. `dwb-host` long-polls for work, applies its local permission policy, executes or asks for approval, and replies.
5. The client polls for or receives the final result.

## Authentication

Account keys associate hosts with an account. Device keys authenticate a host identity to the relay. Session/client tokens scope cloud-side access to one session. All are bearer or signing credentials and must be rotated after suspected disclosure.

## Operations

The protocol supports file reads and edits, shell commands, background jobs, image transfer, user messages, approvals, context exchange, and liveness operations. Capability fields allow newer clients to avoid assuming that every peer supports every operation.

## Approval semantics

The host, not the relay, is the final policy enforcement point. The effective permission mode cannot exceed the locally configured maximum. Invalid or unknown modes are rejected rather than interpreted as `full`.

## Replay and idempotency

Requests carry operation identities. A retried request must return the prior result or remain pending rather than execute twice. Callers should treat network timeout as unknown completion until the result endpoint resolves it.

This document is an overview, not a stable wire-format specification. Exact request structures are defined in `internal/proto` and covered by compatibility tests.
