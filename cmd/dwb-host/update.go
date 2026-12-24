package main

// The configured HTTPS relay is the update authority. Its SHA-256 detects transfer errors.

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

// SF publishes semantic versions; SP uses opaque random identifiers. Older
// hosts used dates. Compare SemVer numeric parts without machine-word overflow.
var (
	dateVersion   = regexp.MustCompile(`^[0-9]{4}\.[0-9]{2}\.[0-9]{2}(\.[0-9]+)?$`)
	randomVersion = regexp.MustCompile(`^v[0-9a-z]+$`)
)

var semantic = regexp.MustCompile(`^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-([0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*))?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$`)

func numeric(s string) bool { return strings.Trim(s, "0123456789") == "" }
func semanticParts(version string) []string {
	if len(version) > 128 {
		return nil
	}
	parts := semantic.FindStringSubmatch(version)
	if parts == nil {
		return nil
	}
	for _, p := range strings.Split(parts[5], ".") {
		if numeric(p) && len(p) > 1 && p[0] == '0' {
			return nil
		}
	}
	return parts
}

func newerSemantic(a, b []string) bool {
	for i := 1; i <= 3; i++ {
		if a[i] != b[i] {
			return greater(a[i], b[i])
		}
	}
	if a[5] == "" || b[5] == "" {
		return b[5] != ""
	}
	x, y := strings.Split(a[5], "."), strings.Split(b[5], ".")
	for i := 0; i < min(len(x), len(y)); i++ {
		if x[i] != y[i] {
			return greater(x[i], y[i])
		}
	}
	return len(x) > len(y)
}

func greater(a, b string) bool {
	if numeric(a) != numeric(b) {
		return numeric(b)
	}
	if numeric(a) && len(a) != len(b) {
		return len(a) > len(b)
	}
	return a > b
}

// needsUpdate reports whether a client at cur should replace itself with the
// published latest. Random versions carry no order, so any difference is new;
// date versions only move forward; a random build never goes back to a date
// one. Semantic releases only move forward. dev and unknown builds are
// never replaced.
func needsUpdate(cur, latest string) bool {
	switch {
	case cur == "dev" || cur == latest:
		return false
	case semanticParts(latest) != nil:
		if old := semanticParts(cur); old != nil {
			return newerSemantic(semanticParts(latest), old)
		}
		return randomVersion.MatchString(cur) || dateVersion.MatchString(cur)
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
	st, err := os.Lstat(exe)
	if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0122 != 0100 || st.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 {
		return errors.New("unsafe host executable")
	}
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
	n, err := io.Copy(io.MultiWriter(f, sum), io.LimitReader(body, maxHostBytes+1))
	if err == nil && (n == 0 || n > maxHostBytes) {
		err = errors.New("invalid host download size")
	}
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
	if err = os.Chmod(tmp, st.Mode().Perm()); err != nil {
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
