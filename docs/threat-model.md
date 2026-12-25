# Threat model

## Assets

- Local source code, documents, credentials, networks, and connected devices.
- Account keys, device keys, session tokens, and approval decisions.
- Commands, file contents, diffs, output, messages, shared context, and transcript history.
- Release artifacts and update metadata.

## Trust boundaries

1. The local operating-system account running `dwb-host`.
2. The configured relay and its operators.
3. The cloud agent runtime and anyone who controls its prompt or environment.
4. The browser and authenticated web-console session.
5. The release and update supply chain.

## Threats and controls

### Malicious or prompt-injected agent

An agent can request destructive commands or sensitive files. Start in `ask` or `plan`, review approvals, select a narrow workspace, and run the host as a least-privileged OS user. With no permission flags the host starts in `ask` but permits an intentional Web Console change up to the default local ceiling of `full`; use `-mode ask` or `-max-mode ask` when a hard `ask` ceiling is required. Permission modes are not a sandbox.

### Compromised relay

The relay can observe relayed plaintext, attempt to deliver operations, and—when production v1.2 automatic updates are enabled—act as the host update authority. The local permission ceiling limits operation modes, but it does not make relay-visible data secret.

The automatic updater verifies a SHA-256 supplied by the same HTTPS relay that supplies the binary. This catches a mismatch or transfer corruption, not a malicious publisher substitution: a compromised relay can serve a binary and matching digest. Disable updates with `-no-update` or `DWB_NO_UPDATE=1`, stop the host, end affected sessions, and rotate account credentials if relay compromise is suspected.

### Stolen account/session token

Tokens are bearer credentials. Store them only in the protected host state directory, rotate them through the console, and revoke affected sessions. Device request signatures do not make a stolen user token harmless.

### Local user or malware

A process running as the same OS user may read host memory/state, replace trusted local files, or interfere with terminal approvals. OS account security is outside dwb's boundary.

### Context disclosure

Local instruction files and skill or handoff metadata can reveal sensitive details. Context sharing is off by default; enable `-share-context` only after reviewing what may be sent through the relay.

### Supply-chain compromise

Production v1.2 automatic updates do not verify an independent publisher signature. GitHub releases may separately provide checksums, attestations, or provenance for manual verification, but users must confirm that those assets exist for the exact release. The source workflow alone is not evidence that v1.2 was signed.

### Transcript disclosure

Requested file contents and output can be retained by the relay. Delete sessions when no longer needed and avoid sending secrets. The hosted relay is not end-to-end encrypted.

## Out of scope

- Protecting a machine already compromised at the OS or administrator level.
- Treating arbitrary shell execution as a container or VM sandbox.
- Hiding traffic metadata from the relay or network provider.
- Guaranteeing access through every enterprise proxy or firewall.
