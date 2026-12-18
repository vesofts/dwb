package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/vesofts/dwb/internal/proto"
)

func TestPhoneArgsEmpty(t *testing.T) {
	if err := phoneArgs(&proto.Request{}, nil); err == nil {
		t.Fatal("want usage error for dwb phone with no tool")
	}
}

func TestSaveOutPrivate(t *testing.T) {
	t.Chdir(t.TempDir())
	dir := filepath.Join(stateDir, "out", "img")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// an existing world-readable file at the target
	if err := os.WriteFile(filepath.Join(dir, "a.png"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	p := saveOut(filepath.Join("out", "img"), "a.png", []byte("new"))
	assertPrivate(t, p, "new")
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir mode %v, want 0700", fi.Mode().Perm())
	}
}

func TestSaveOutReplacesSymlink(t *testing.T) {
	t.Chdir(t.TempDir())
	victim, _ := filepath.Abs("victim")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateDir, "out")
	_ = os.MkdirAll(dir, 0o700)
	if err := os.Symlink(victim, filepath.Join(dir, "x.txt")); err != nil {
		t.Fatal(err)
	}
	p := saveOut("out", "x.txt", []byte("secret"))
	assertPrivate(t, p, "secret")
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Fatalf("symlink target was written through: %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, ".save-*")); len(left) != 0 {
		t.Fatalf("temp files left behind: %v", left)
	}
}

func assertPrivate(t *testing.T, p, want string) {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%s mode %v, want regular 0600", p, fi.Mode())
	}
	if b, _ := os.ReadFile(p); string(b) != want {
		t.Fatalf("content %q, want %q", b, want)
	}
}
