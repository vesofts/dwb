package main

// Relay checksums do not authenticate releases. Never auto-install relay binaries.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"
)

// version is set at build time (-X main.version=…); "dev" never updates.
// See needsUpdate for the version formats.
var version = "dev"

func platformName() string { return platformFor(runtime.GOOS, runtime.GOARCH) }

// platformFor matches the relay's dist names, i.e. `uname -s`-`uname -m`:
// Apple silicon reports arm64, Linux on ARM reports aarch64; the 32-bit ARM
// build is named after the most restrictive kernel (armv6l) because it runs
// on armv6/7/8 alike. MIPS dist names carry the byte order (mips/mipsle),
// which runtime.GOARCH already knows.
func platformFor(goos, goarch string) string {
	os_ := map[string]string{"darwin": "Darwin", "linux": "Linux"}[goos]
	arch := map[string]string{"amd64": "x86_64", "arm64": "aarch64", "arm": "armv6l", "mipsle": "mipsle", "mips": "mips"}[goarch]
	if goos == "darwin" && goarch == "arm64" {
		arch = "arm64"
	}
	if os_ == "" || arch == "" {
		return ""
	}
	return os_ + "-" + arch
}

// Release versions are either the legacy build date (2026.11.13.1200) or
// v<random> (lowercase letters/digits). "v" sorts after any digit, so
// pre-migration clients, which update when latest > theirs, move to the
// first random build by themselves.
var (
	dateVersion   = regexp.MustCompile(`^[0-9]{4}\.[0-9]{2}\.[0-9]{2}(\.[0-9]+)?$`)
	randomVersion = regexp.MustCompile(`^v[0-9a-z]+$`)
)

// needsUpdate reports whether a client at cur should replace itself with the
// published latest. Random versions carry no order, so any difference is new;
// date versions only move forward; a random build never goes back to a date
// one. dev builds and anything not in either format (hand-built versions) are
// never replaced.
func needsUpdate(cur, latest string) bool {
	switch {
	case cur == "dev" || cur == latest:
		return false
	case randomVersion.MatchString(latest):
		return dateVersion.MatchString(cur) || randomVersion.MatchString(cur)
	case dateVersion.MatchString(latest):
		return dateVersion.MatchString(cur) && latest > cur
	}
	return false
}

// restartEnv marks the process exec'd right after an update. That process
// does not update again, so a version.json that disagrees with the published
// binary cannot cause an exec loop. The marker is removed at startup, so
// child processes and the next manual start check for updates as usual.
const restartEnv = "DWB_UPDATE_RESTARTED"

var errNotWritable = errors.New("binary directory not writable")

func takeRestartMarker() (string, bool) {
	v, ok := os.LookupEnv(restartEnv)
	os.Unsetenv(restartEnv)
	return v, ok
}

func restartEnviron(env []string, to string) []string {
	out := make([]string, 0, len(env)+1)
	for _, e := range env {
		if !strings.HasPrefix(e, restartEnv+"=") {
			out = append(out, e)
		}
	}
	return append(out, restartEnv+"="+to)
}

// parseVersionOutput reads the "dwb-host <version>" line printed by -version.
func parseVersionOutput(out string) string {
	f := strings.Fields(out)
	if len(f) != 2 || f[0] != "dwb-host" {
		return ""
	}
	return f[1]
}

// probeVersion runs a candidate binary with -version (updates off) and
// returns the version it reports.
func probeVersion(path string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, "-version")
	cmd.Env = append(os.Environ(), "DWB_NO_UPDATE=1")
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return parseVersionOutput(string(out)), nil
}

// installUpdate writes body to a fresh, uniquely named temp file next to exe
// (O_EXCL, so symlinks and concurrent updaters cannot interfere), checks the
// SHA-256 and that the binary reports wantVersion, then atomically renames it
// over exe. On any failure exe is untouched and the temp file removed.
func installUpdate(exe string, body io.Reader, wantSHA, wantVersion string, probe func(string) (string, error)) (err error) {
	f, err := os.CreateTemp(filepath.Dir(exe), ".dwb-host-update-*")
	if err != nil {
		return fmt.Errorf("%w: %v", errNotWritable, err)
	}
	tmp := f.Name()
	defer func() {
		if err != nil {
			os.Remove(tmp)
		}
	}()
	sum := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, sum), body)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if hex.EncodeToString(sum.Sum(nil)) != wantSHA {
		return errors.New("checksum mismatch")
	}
	if err = os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	got, perr := probe(tmp)
	if perr != nil {
		return fmt.Errorf("new binary does not run: %v", perr)
	}
	if got != wantVersion {
		return fmt.Errorf("new binary reports version %q, expected %q", got, wantVersion)
	}
	if err = os.Rename(tmp, exe); err != nil {
		return fmt.Errorf("%w: %v", errNotWritable, err)
	}
	return nil
}
