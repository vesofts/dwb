# Build and release verification

## Build from source

Use the Go version declared in `go.mod`:

```sh
go mod download
go test ./...
go build -trimpath -o dwb ./cmd/dwb
go build -trimpath -o dwb-host ./cmd/dwb-host
```

Release builds embed the version and commit and set a deterministic source date. Platform differences and Go toolchain metadata may prevent byte-for-byte equality across arbitrary environments; the release provenance records the builder and source commit.

## Verify a release

1. Download the artifact, `SHA256SUMS`, and `SHA256SUMS.sigstore.json` from the same immutable GitHub Release.
2. Verify the keyless Sigstore bundle against the `vesofts/dwb` repository identity:

```sh
cosign verify-blob \
  --bundle SHA256SUMS.sigstore.json \
  --certificate-identity-regexp '^https://github.com/vesofts/dwb/.github/workflows/release.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com \
  SHA256SUMS
```

3. Verify the artifact checksum:

```sh
sha256sum -c SHA256SUMS --ignore-missing
```

4. Inspect the release attestation/SBOM before installing on a sensitive machine.

Automatic installation is currently disabled. A future updater must enforce the same immutable-release, signature, provenance, checksum and anti-rollback policy before replacing a binary.
