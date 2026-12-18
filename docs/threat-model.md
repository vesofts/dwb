# Threat model

## Assets

- Local source code, documents, credentials, networks, and connected devices.
- Account keys, device keys, session tokens, and approval decisions.
- Commands, file contents, diffs, output, messages, and transcript history.
- Release artifacts and update metadata.

## Trust boundaries

1. The local operating-system account running `dwb-host`.
2. The configured relay and its operators.
3. The cloud agent runtime and anyone who controls its prompt or environment.
4. The browser and authenticated web-console session.
5. The release and update supply chain.

## Threats and controls

### Malicious or prompt-injected agent

An agent can request destructive commands or sensitive files. Use `ask` or `plan`, review approvals, select a narrow workspace, and run the host as a least-privileged OS user. Permission modes are not a sandbox.

### Compromised relay

The relay can observe relayed plaintext and attempt to deliver operations. The host-enforced maximum permission prevents silent privilege escalation, but a compromised relay remains able to observe data that a permitted operation returns. End the session, rotate the account key, and stop the host if compromise is suspected.

### Stolen account/session token

Tokens are bearer credentials. Store them only in the protected host state directory, rotate them through the console, and revoke affected sessions. Device signatures do not make a stolen user token harmless.

### Local user or malware

A process running as the same OS user may read host memory/state or interfere with terminal approvals. OS account security is outside dwb's boundary.

### Supply-chain compromise

Release artifacts are versioned and checked against a signed manifest and provenance. Automatic update is disabled when verification fails. Users should verify GitHub release attestations and checksums.

### Transcript disclosure

Requested file contents and output can be retained by the relay. Delete sessions when no longer needed and avoid sending secrets. The hosted relay is not end-to-end encrypted.

## Out of scope

- Protecting a machine already compromised at the OS or administrator level.
- Treating arbitrary shell execution as a container or VM sandbox.
- Hiding traffic metadata from the relay or network provider.
- Guaranteeing access through every enterprise proxy or firewall.
