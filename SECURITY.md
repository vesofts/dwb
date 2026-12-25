# Security policy

## Supported versions

Only the newest published release is supported. Security fixes may require upgrading both `dwb` and `dwb-host`.

## Reporting a vulnerability

Email **hello@vesofts.com** with the subject `dwb security`. Include the affected version, reproduction steps, impact, and any proposed mitigation. Do not include live account keys, device keys, private repository contents, or customer data.

We aim to acknowledge reports within 3 business days and provide an initial assessment within 10 business days. Please allow reasonable time for a fix before public disclosure.

## Release and update trust

Production v1.2 permits automatic `dwb-host` updates from the configured HTTPS relay. The relay supplies both the binary and its SHA-256 value. The host verifies that digest, the candidate's reported version, update ordering, and safe atomic installation conditions, but the digest does **not** authenticate the publisher independently of the relay. A compromised relay could provide a malicious binary and a matching digest. Disable automatic host updates with `-no-update` or `DWB_NO_UPDATE=1` when that trust is unacceptable.

GitHub releases may separately include checksums, attestations, or provenance. Verify the assets actually attached to the release you use as described in [docs/build-verification.md](docs/build-verification.md). Do not treat v1.2 as a signed release merely because the source tree contains a signing workflow.
