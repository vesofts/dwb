# Build and release verification

## Build from source

Use the Go version declared in `go.mod`:

```sh
go mod download
go test ./...
go vet ./...
go build -trimpath -o dwb ./cmd/dwb
go build -trimpath -o dwb-host ./cmd/dwb-host
```

Release builds embed a version. Platform differences and Go toolchain metadata may prevent byte-for-byte equality across arbitrary environments, so record the source commit and toolchain used for a local build.

## Production v1.2 automatic updates

For supported release builds and platforms, `dwb-host` can automatically update from its configured HTTPS relay unless `-no-update` or `DWB_NO_UPDATE=1` is set. The host:

1. Fetches the current version and per-platform SHA-256 from the relay.
2. Downloads the platform binary from the same relay without following redirects.
3. Enforces size, version-ordering, executable, and installation-directory checks.
4. Verifies the downloaded bytes against the relay-provided SHA-256.
5. Runs the candidate with `-version` and atomically replaces the existing binary only when the reported version matches.

The SHA-256 verifies consistency with the relay's metadata; it is **not** an independent publisher signature because the relay supplies both the metadata and the binary. Production v1.2 therefore trusts the configured HTTPS relay as its update authority. A relay compromise can defeat this check by serving a modified binary and matching digest.

## GitHub release assets

GitHub releases are a separate distribution channel and may include a checksum manifest, Sigstore bundle, SBOM, or GitHub build provenance. Inspect the assets attached to the exact release before relying on any of them. The presence of signing and attestation steps in the repository workflow does not prove that an already-published release used that workflow, and v1.2 is not claimed here as a signed release.

When a later release actually includes `SHA256SUMS` and `SHA256SUMS.sigstore.json`, the bundle can be checked against the repository workflow identity:

```sh
cosign verify-blob \
  --bundle SHA256SUMS.sigstore.json \
  --certificate-identity-regexp '^https://github.com/vesofts/dwb/.github/workflows/release.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  SHA256SUMS
```

Then verify the downloaded artifact against the manifest:

```sh
sha256sum -c SHA256SUMS --ignore-missing
```

On macOS, use `shasum -a 256` to compare an individual artifact if GNU `sha256sum` is unavailable. GitHub provenance, when present, is additional evidence for manually downloaded assets; production v1.2's automatic updater does not consume it.
