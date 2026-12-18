package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func wsHost(t *testing.T) (*host, string) {
	t.Helper()
	dir := t.TempDir()
	return &host{dir: dir}, dir
}

func wsWrite(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

type wsTree struct {
	Path    string `json:"path"`
	Entries []struct {
		Name string `json:"name"`
		Path string `json:"path"`
		Dir  bool   `json:"dir"`
		Size int64  `json:"size"`
	} `json:"entries"`
	More int `json:"more"`
}

func wsList(t *testing.T, h *host, args ...string) wsTree {
	t.Helper()
	out, code := h.workspaceTree(args)
	if code != 0 {
		t.Fatalf("tree %v: %d %s", args, code, out)
	}
	var tr wsTree
	if err := json.Unmarshal([]byte(out), &tr); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return tr
}

func wsNames(tr wsTree) string {
	var n []string
	for _, e := range tr.Entries {
		n = append(n, e.Name)
	}
	return strings.Join(n, ",")
}

func TestWorkspaceEscape(t *testing.T) {
	h, dir := wsHost(t)
	outside := t.TempDir()
	wsWrite(t, filepath.Join(outside, "secret.txt"), []byte("secret"))
	wsWrite(t, filepath.Join(dir, "in", "a.txt"), []byte("a"))
	if err := os.Symlink(outside, filepath.Join(dir, "out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "in"), filepath.Join(dir, "inlink")); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"..", "../x", "in/../../x", outside, "/etc", "out", "out/secret.txt", "a\x00b"} {
		if out, code := h.workspaceTree([]string{rel}); code != 1 {
			t.Fatalf("tree %q: want exit 1, got %d %s", rel, code, out)
		}
		if out, code := h.workspacePeek([]string{rel}); code != 1 {
			t.Fatalf("peek %q: want exit 1, got %d %s", rel, code, out)
		}
	}
	if out, _ := h.workspacePeek([]string{"out/secret.txt"}); !strings.Contains(out, "outside the workspace") {
		t.Fatalf("want outside message, got %s", out)
	}
	if tr := wsList(t, h, "inlink"); wsNames(tr) != "a.txt" || tr.Entries[0].Path != "inlink/a.txt" {
		t.Fatalf("inner symlink: %+v", tr)
	}
	if out, code := h.workspacePeek([]string{"inlink/a.txt"}); code != 0 || !strings.Contains(out, `"text":"a"`) {
		t.Fatalf("peek via inner symlink: %d %s", code, out)
	}
	root := wsList(t, h, "")
	if root.Path != "" || wsNames(root) != "in,inlink" {
		t.Fatalf("escaping symlink must not be listed: %s", wsNames(root))
	}
	if !root.Entries[1].Dir {
		t.Fatal("inner dir symlink should be a dir")
	}
}

func TestWorkspaceTreeHiddenGitAndOrder(t *testing.T) {
	h, dir := wsHost(t)
	wsWrite(t, filepath.Join(dir, ".git", "HEAD"), []byte("x"))
	wsWrite(t, filepath.Join(dir, ".env"), []byte("x"))
	wsWrite(t, filepath.Join(dir, "b.txt"), []byte("x"))
	wsWrite(t, filepath.Join(dir, "A.txt"), []byte("x"))
	wsWrite(t, filepath.Join(dir, "zdir", "f"), []byte("x"))
	if got := wsNames(wsList(t, h, "")); got != "zdir,A.txt,b.txt" {
		t.Fatalf("default: %s", got)
	}
	if got := wsNames(wsList(t, h, "", "-a")); got != "zdir,.env,A.txt,b.txt" {
		t.Fatalf("-a: %s", got)
	}
	if tr := wsList(t, h, "./zdir/"); tr.Path != "zdir" || tr.Entries[0].Path != "zdir/f" {
		t.Fatalf("sub: %+v", tr)
	}
	if out, code := h.workspaceTree([]string{"b.txt"}); code != 1 {
		t.Fatalf("file as dir: %d %s", code, out)
	}
	if out, code := h.workspaceTree([]string{"missing"}); code != 1 {
		t.Fatalf("missing: %d %s", code, out)
	}
}

func TestWorkspaceTreeLimit(t *testing.T) {
	h, dir := wsHost(t)
	for i := 0; i < maxEntries+5; i++ {
		wsWrite(t, filepath.Join(dir, fmt.Sprintf("f%04d", i)), nil)
	}
	tr := wsList(t, h, "")
	if len(tr.Entries) != maxEntries || tr.More != 5 {
		t.Fatalf("entries %d more %d", len(tr.Entries), tr.More)
	}
}

type wsPeekOut struct {
	Path     string  `json:"path"`
	Size     int64   `json:"size"`
	Binary   bool    `json:"binary"`
	TooLarge bool    `json:"too_large"`
	Text     *string `json:"text"`
}

func wsPeek(t *testing.T, h *host, rel string) wsPeekOut {
	t.Helper()
	out, code := h.workspacePeek([]string{rel})
	if code != 0 {
		t.Fatalf("peek %s: %d %s", rel, code, out)
	}
	var p wsPeekOut
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWorkspacePeek(t *testing.T) {
	h, dir := wsHost(t)
	wsWrite(t, filepath.Join(dir, "t.txt"), []byte("héllo\n"))
	wsWrite(t, filepath.Join(dir, "nul.bin"), []byte("ab\x00cd"))
	wsWrite(t, filepath.Join(dir, "bad.txt"), []byte("ab\xff\xfecd"))
	wsWrite(t, filepath.Join(dir, "big.txt"), bytes.Repeat([]byte("a"), maxPeekBytes+1))
	// a multi-byte rune straddling the 8000-byte sample boundary is still text
	cut := append(bytes.Repeat([]byte("a"), peekSniff-1), []byte("é tail")...)
	wsWrite(t, filepath.Join(dir, "cut.txt"), cut)
	wsWrite(t, filepath.Join(dir, "d", "x"), nil)

	if p := wsPeek(t, h, "t.txt"); p.Binary || p.TooLarge || p.Text == nil || *p.Text != "héllo\n" || p.Size != 7 || p.Path != "t.txt" {
		t.Fatalf("text: %+v", p)
	}
	if p := wsPeek(t, h, "nul.bin"); !p.Binary || p.Text != nil {
		t.Fatalf("nul: %+v", p)
	}
	if p := wsPeek(t, h, "bad.txt"); !p.Binary || p.Text != nil {
		t.Fatalf("invalid utf8: %+v", p)
	}
	if p := wsPeek(t, h, "big.txt"); !p.TooLarge || p.Text != nil || p.Size != maxPeekBytes+1 {
		t.Fatalf("big: %+v", p)
	}
	if p := wsPeek(t, h, "cut.txt"); p.Binary || p.Text == nil || *p.Text != string(cut) {
		t.Fatalf("cut rune: binary=%v", p.Binary)
	}
	if out, code := h.workspacePeek([]string{"d"}); code != 1 {
		t.Fatalf("dir: %d %s", code, out)
	}
	if out, code := h.workspacePeek([]string{""}); code != 1 {
		t.Fatalf("root: %d %s", code, out)
	}
}
