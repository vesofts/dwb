# Security policy

## Supported versions

Only the newest release listed on GitHub is supported. Security fixes may require upgrading both `dwb` and `dwb-host`.

## Reporting a vulnerability

Email **hello@vesofts.com** with the subject `dwb security`. Include the affected version, reproduction steps, impact, and any proposed mitigation. Do not include live account keys, device keys, private repository contents, or customer data.

We aim to acknowledge reports within 3 business days and provide an initial assessment within 10 business days. Please allow reasonable time for a fix before public disclosure.

## Release trust

Verify release checksums and signatures as described in [docs/build-verification.md](docs/build-verification.md). If a signing key is suspected to be compromised, automatic updates are disabled until a new key and recovery notice are published through both GitHub and getdwb.com.
