package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestNeedsUpdate(t *testing.T) {
	cases := []struct {
		cur, latest string
		want        bool
	}{
		{"v1.9.0", "v1.10.0", true},
		{"v2.0.0", "v1.99.0", false},
		{"v2.0.0-rc.9", "v2.0.0-rc.10", true},
		{"v1.0.0", "v1.0.0-beta", false},
		{"v1.0.0", "v1.0.0+build", false},
		{"dev", "v1.0.0", false},
		{"dev", "vk3x9q2", false}, // dev never updates
		{"dev", "2026.11.13.1200", false},
		{"vk3x9q2", "vk3x9q2", false}, // same build
		{"vk3x9q2", "va0000z", true},  // random: any difference is new
		{"vzz", "vaa", true},
		{"2026.11.13.1200", "vk3x9q2", true},         // old date client migrates
		{"vk3x9q2", "2026.11.13.1200", false},        // never back to a date build
		{"2026.11.13.1200", "2026.11.14.0900", true}, // dates: only newer
		{"2026.11.14.0900", "2026.11.13.1200", false},
		{"2026.11.13.1200", "2026.11.13.1200", false},
		{"my-patched-build", "vk3x9q2", false}, // manual versions are left alone
		{"vk3x9q2", "garbage!", false},
		{"vk3x9q2", "", false},
		{"", "vk3x9q2", false},
	}
	for _, c := range cases {
		if got := needsUpdate(c.cur, c.latest); got != c.want {
			t.Errorf("needsUpdate(%q, %q) = %v, want %v", c.cur, c.latest, got, c.want)
		}
	}
}

// Random versions must sort after date versions so pre-migration clients
// (which update when latest > theirs) pick up the first random build.
func TestRandomSortsAfterDate(t *testing.T) {
	if !("v0" > "2099.12.31.2359") {
		t.Fatal("v-prefixed versions must sort after date versions")
	}
}

func TestPlatformFor(t *testing.T) {
	cases := map[[2]string]string{
		{"darwin", "arm64"}:  "Darwin-arm64", // uname -m on Apple silicon
		{"darwin", "amd64"}:  "Darwin-x86_64",
		{"linux", "arm64"}:   "Linux-aarch64",
		{"linux", "amd64"}:   "Linux-x86_64",
		{"windows", "amd64"}: "",
		{"linux", "386"}:     "",
		{"linux", "arm"}:     "Linux-armv6l",
		{"linux", "mipsle"}:  "Linux-mipsle",
		{"linux", "mips"}:    "Linux-mips",
	}
	for in, want := range cases {
		if got := platformFor(in[0], in[1]); got != want {
			t.Errorf("platformFor(%s,%s) = %q, want %q", in[0], in[1], got, want)
		}
	}
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func okProbe(want string) func(string) (string, error) {
	return func(string) (string, error) { return want, nil }
}

func leftovers(t *testing.T, dir string) []string {
	t.Helper()
	m, _ := filepath.Glob(filepath.Join(dir, ".dwb-host-update-*"))
	return m
}

func TestInstallUpdateReplacesAtomically(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "dwb-host")
	os.WriteFile(exe, []byte("old"), 0o755)
	body := []byte("new binary")
	if err := installUpdate(exe, bytes.NewReader(body), sha(body), "vabc", okProbe("vabc")); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(exe)
	st, _ := os.Stat(exe)
	if string(got) != "new binary" || st.Mode().Perm()&0o100 == 0 {
		t.Fatalf("exe = %q mode %v", got, st.Mode())
	}
	if l := leftovers(t, dir); len(l) != 0 {
		t.Fatalf("temp files left: %v", l)
	}
}

// The old fixed "<exe>.new" path is never used, so a planted symlink there
// cannot redirect the download.
func TestInstallUpdateIgnoresPlantedSymlink(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "dwb-host")
	victim := filepath.Join(dir, "victim")
	os.WriteFile(exe, []byte("old"), 0o755)
	os.WriteFile(victim, []byte("keep"), 0o644)
	os.Symlink(victim, exe+".new")
	body := []byte("new")
	if err := installUpdate(exe, bytes.NewReader(body), sha(body), "vabc", okProbe("vabc")); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("symlink target overwritten: %q", b)
	}
}

func TestInstallUpdateRejects(t *testing.T) {
	body := []byte("new")
	for name, c := range map[string]struct {
		sum   string
		probe func(string) (string, error)
	}{
		"bad sha":          {sha([]byte("other")), okProbe("vabc")},
		"version mismatch": {sha(body), okProbe("vold")},
		"probe fails":      {sha(body), func(string) (string, error) { return "", errors.New("exec format error") }},
	} {
		dir := t.TempDir()
		exe := filepath.Join(dir, "dwb-host")
		os.WriteFile(exe, []byte("old"), 0o755)
		if err := installUpdate(exe, bytes.NewReader(body), c.sum, "vabc", c.probe); err == nil {
			t.Errorf("%s: want error", name)
		}
		if b, _ := os.ReadFile(exe); string(b) != "old" {
			t.Errorf("%s: exe replaced: %q", name, b)
		}
		if l := leftovers(t, dir); len(l) != 0 {
			t.Errorf("%s: temp files left: %v", name, l)
		}
	}
}

func TestInstallUpdateUnwritableDir(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores permissions")
	}
	dir := t.TempDir()
	exe := filepath.Join(dir, "dwb-host")
	os.WriteFile(exe, []byte("old"), 0o755)
	os.Chmod(dir, 0o555)
	defer os.Chmod(dir, 0o755)
	body := []byte("new")
	if err := installUpdate(exe, bytes.NewReader(body), sha(body), "vabc", okProbe("vabc")); !errors.Is(err, errNotWritable) {
		t.Fatalf("err = %v, want errNotWritable", err)
	}
}

// Concurrent updaters each use their own temp file; the result is one
// complete binary, never a mix.
func TestInstallUpdateConcurrent(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "dwb-host")
	os.WriteFile(exe, []byte("old"), 0o755)
	body := bytes.Repeat([]byte("0123456789"), 100000)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := installUpdate(exe, bytes.NewReader(body), sha(body), "vabc", okProbe("vabc")); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if b, _ := os.ReadFile(exe); !bytes.Equal(b, body) {
		t.Fatal("exe corrupted")
	}
	if l := leftovers(t, dir); len(l) != 0 {
		t.Fatalf("temp files left: %v", l)
	}
}

func TestParseVersionOutput(t *testing.T) {
	if v := parseVersionOutput("dwb-host vabc\n"); v != "vabc" {
		t.Fatal(v)
	}
	if v := parseVersionOutput("garbage"); v != "" {
		t.Fatal(v)
	}
}

// After an update restart the new process does not update again (even if
// version.json and the binary disagree), but the marker is consumed so the
// next manual start, and child processes, check normally.
func TestRestartMarker(t *testing.T) {
	t.Setenv(restartEnv, "vabc")
	to, ok := takeRestartMarker()
	if !ok || to != "vabc" {
		t.Fatalf("got %q %v", to, ok)
	}
	if _, set := os.LookupEnv(restartEnv); set {
		t.Fatal("marker must be removed from the environment")
	}
	if _, ok := takeRestartMarker(); ok {
		t.Fatal("marker must be one-shot")
	}
}

func TestRestartEnv(t *testing.T) {
	env := restartEnviron([]string{"A=1", restartEnv + "=vold", "B=2"}, "vnew")
	n := 0
	for _, e := range env {
		if strings.HasPrefix(e, restartEnv+"=") {
			n++
			if e != restartEnv+"=vnew" {
				t.Fatal(e)
			}
		}
	}
	if n != 1 || len(env) != 3 {
		t.Fatalf("%v", env)
	}
}
