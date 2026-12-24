package main

import (
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/vesofts/dwb/internal/proto"
)

func TestRegisterOfflineTimeoutAndDaemonCapability(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	oldName := sessionName
	sessionName = "timeout-test"
	defer func() { sessionName = oldName }()
	var body map[string]any
	var capability string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		capability = req.Header.Get(proto.HeaderOfflineTimeout)
		body = nil
		if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(proto.RegisterResp{Code: "abcd1234", HostToken: "token"})
	}))
	defer server.Close()
	zero := int64(0)
	h := &host{relay: server.URL, dir: t.TempDir(), http: server.Client(), offlineTimeoutSeconds: &zero}
	h.ui = newUI(make(chan string), nil, nil)
	h.ui.headless = true
	h.register()
	if body["offline_timeout_seconds"] != float64(0) || capability != "" {
		t.Fatalf("session registration: %v %q", body, capability)
	}
	h.daemon = true
	h.register()
	if _, exists := body["offline_timeout_seconds"]; exists || capability != "1" {
		t.Fatalf("daemon registration: %v %q", body, capability)
	}
}

// The web console renders the ls response with d.entries.filter(...) outside
// its try/catch, so a nil slice (JSON null) leaves the directory pane stuck
// on "加载中…" forever. An empty directory must marshal as [] instead.
func TestListEmptyDirMarshalsEntriesAsArray(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	out, code := (&host{}).list(nil)
	if code != 0 {
		t.Fatalf("list failed: %s", out)
	}
	if !strings.Contains(out, `"entries":[]`) {
		t.Fatalf("empty dir must marshal entries as [], got: %s", out)
	}
}

// Non-empty dirs keep working, and dotfiles are hidden by default.
func TestListEntriesContent(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, "sub"), 0o755)
	os.WriteFile(filepath.Join(home, "file.txt"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(home, ".hidden"), []byte("x"), 0o644)
	t.Setenv("HOME", home)
	out, code := (&host{}).list(nil)
	if code != 0 {
		t.Fatalf("list failed: %s", out)
	}
	if !strings.Contains(out, `"entries":[`) || strings.Contains(out, `"entries":null`) {
		t.Fatalf("entries must be a non-null array: %s", out)
	}
	for _, want := range []string{`"name":"sub"`, `"dir":true`, `"name":"file.txt"`, `"dir":false`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in: %s", want, out)
		}
	}
	if strings.Contains(out, `"name":".hidden"`) {
		t.Fatal("dotfiles must be hidden unless -a")
	}
}

func TestLocalPermissionCeiling(t *testing.T) {
	h := &host{}
	if h.mode() != "ask" || allowedMode("bad", "full") || allowedMode("", "full") {
		t.Fatal("unsafe permission default or invalid mode")
	}
	for _, mode := range []string{"full", "edits", "bad"} {
		if h.webSettings(&proto.Request{Args: []string{"mode=" + mode}}) || h.mode() != "ask" {
			t.Fatalf("web accepted %q", mode)
		}
		if _, code := h.startSession([]string{t.TempDir(), "test", "", mode}); code != 2 {
			t.Fatalf("daemon accepted %q", mode)
		}
		if h.childMode(mode) != "ask" {
			t.Fatalf("unsafe saved mode %q", mode)
		}
	}
	h.ctl.mode, h.ctl.maximum = "plan", "plan"
	if h.setMode("edits", "web") || h.childMode("full") != "plan" || h.permit(&proto.Request{Op: proto.OpBash}) == "" {
		t.Fatal("plan ceiling bypassed")
	}
	if !allowedMode("edits", "full") || !allowedMode("plan", "ask") {
		t.Fatal("lower permissions rejected")
	}
}

func TestPermissionMaximum(t *testing.T) {
	for _, tc := range []struct {
		args string
		want string // "" = must be rejected
	}{
		// default: start in ask, the web console may switch up to full
		{"", "full"},
		// an explicit -mode still limits the ceiling
		{"-mode ask", "ask"}, {"-mode plan", "plan"}, {"-mode edits", "edits"}, {"-mode full", "full"},
		{"-auto", "edits"}, {"-full", "full"},
		{"-mode ask -max-mode full", "full"}, {"-max-mode edits", "edits"}, {"-max-mode plan", ""},
		{"-mode full -max-mode ask", ""}, {"-max-mode wrong", ""},
	} {
		fs := flag.NewFlagSet("host", flag.ContinueOnError)
		getMode := permissionFlags(fs)
		maxMode := fs.String("max-mode", "", "")
		if err := fs.Parse(strings.Fields(tc.args)); err != nil {
			t.Fatal(err)
		}
		got, err := permissionMaximum(fs, getMode(), *maxMode)
		if tc.want == "" {
			if err == nil {
				t.Errorf("%q: accepted, maximum %q", tc.args, got)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("%q: got %q, %v; want %q", tc.args, got, err, tc.want)
		}
	}
}

func TestSessionsInheritCeiling(t *testing.T) {
	h := &host{relay: "https://relay.test"}
	h.ctl.mode, h.ctl.maximum = "ask", "full" // the default daemon
	if h.childMode(defaultMode) != "ask" || h.childMode("full") != "full" || !allowedMode("full", h.ceiling()) {
		t.Fatal("daemon with the default ceiling must start in ask and allow full")
	}
	if got := strings.Join(h.sessionArgs("/d", "n", "g", "ask"), " "); !strings.HasSuffix(got, "-mode ask -max-mode full") {
		t.Fatalf("child args lose the ceiling: %s", got)
	}
	h.ctl.mode, h.ctl.maximum = "edits", "edits" // lowered at the terminal
	if h.childMode("full") != "edits" || allowedMode("full", h.ceiling()) {
		t.Fatal("terminal ceiling bypassed")
	}
	if got := strings.Join(h.sessionArgs("/d", "n", "g", "ask"), " "); !strings.HasSuffix(got, "-mode ask -max-mode edits") {
		t.Fatalf("child args exceed the daemon ceiling: %s", got)
	}
	if (&host{}).ceiling() != "ask" {
		t.Fatal("a host that never set a ceiling must stay at ask")
	}
}

func TestPrivateHostState(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	if err := os.MkdirAll(sessionDir(), 0755); err != nil {
		t.Fatal(err)
	}
	h := &host{dir: home, reads: map[string]string{}}
	for _, path := range []string{keyFile(), filepath.Join(deviceHome(), "device.key"), sessionFile()} {
		if err := os.WriteFile(path, []byte("SECRET"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := secureHostState(); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{deviceHome(), sessionDir(), keyFile(), filepath.Join(deviceHome(), "device.key"), sessionFile()} {
		st, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if runtime.GOOS != "windows" && st.Mode().Perm()&077 != 0 {
			t.Errorf("%s is %o", path, st.Mode().Perm())
		}
	}
	paths := []string{".dwb-host/key", ".dwb-host/device.key", ".dwb-host/sessions/" + filepath.Base(sessionFile())}
	if runtime.GOOS != "windows" {
		if err := os.Symlink(keyFile(), filepath.Join(home, "AGENTS.md")); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(keyFile(), filepath.Join(home, "key-copy")); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, "AGENTS.md", "key-copy")
	}
	for _, path := range paths {
		if out, code := h.read([]string{"-force", path + ":1-2"}); code == 0 || strings.Contains(out, "SECRET") {
			t.Errorf("read allowed %s", path)
		}
		if _, files, code := h.pullImg([]string{"-raw", path}); code == 0 || len(files) > 0 {
			t.Errorf("image allowed %s", path)
		}
		if _, code := h.workspacePeek([]string{path}); code == 0 {
			t.Errorf("peek allowed %s", path)
		}
	}
	if _, code := h.list([]string{"~/.dwb-host"}); code == 0 {
		t.Error("private listing allowed")
	}
	if err := os.WriteFile(filepath.Join(home, "CLAUDE.md"), []byte("LOCAL INSTRUCTIONS"), 0600); err != nil {
		t.Fatal(err)
	}
	if h.collectContext() != "" {
		t.Fatal("shared context by default")
	}
	h.shareContext = true
	if got := h.collectContext(); !strings.Contains(got, "LOCAL INSTRUCTIONS") || strings.Contains(got, "SECRET") {
		t.Fatalf("unexpected opt-in context %q", got)
	}
}

func TestDeprecatedPermissionFlags(t *testing.T) {
	for _, tc := range []struct {
		args string
		want string
	}{
		{"", "ask"}, {"-auto", "edits"}, {"-full", "full"}, {"-full -auto", "full"}, {"-auto=false -full=false", "ask"},
		{"-mode ask -full", "ask"}, {"-auto -mode plan", "plan"}, {"-full -mode wrong", "wrong"},
	} {
		fs := flag.NewFlagSet("host", flag.ContinueOnError)
		getMode := permissionFlags(fs)
		if err := fs.Parse(strings.Fields(tc.args)); err != nil {
			t.Fatal(err)
		}
		if got := getMode(); got != tc.want {
			t.Errorf("%q: got %q want %q", tc.args, got, tc.want)
		}
	}
}

func TestDeprecatedPermissionCommands(t *testing.T) {
	for _, tc := range []struct{ cmd, arg, current, want string }{
		{"/auto", "", "ask", "edits"}, {"/auto", "", "edits", "ask"}, {"/full", "on", "ask", "full"}, {"/full", "off", "full", "ask"},
		{"/settings", "auto=true full=false", "ask", "edits"}, {"/settings", "mode=ask full=1", "full", "ask"}, {"/settings", "full=invalid", "ask", ""},
	} {
		if got := legacyCommand(tc.cmd, tc.arg, tc.current); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
	h := &host{}
	for _, arg := range []string{"auto=true", "full=1", "auto=on full=on", "mode=bad full=true", "mode=full auto=false"} {
		if h.webSettings(&proto.Request{Args: strings.Fields(arg)}) || h.mode() != "ask" {
			t.Errorf("legacy settings bypass: %q", arg)
		}
	}
}

func TestPrivateHardlinksAcrossHostTree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	h := &host{dir: home, reads: map[string]string{}}
	for _, name := range []string{"sessions/another-session.json", "logs/debug-other.log", "future/store/secret"} {
		src := filepath.Join(deviceHome(), name)
		if err := os.MkdirAll(filepath.Dir(src), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src, []byte("secret"), 0600); err != nil {
			t.Fatal(err)
		}
		alias := filepath.Join(home, filepath.Base(name))
		if err := os.Link(src, alias); err != nil {
			t.Fatal(err)
		}
		if _, code := h.read([]string{alias}); code == 0 {
			t.Errorf("read alias of %s", name)
		}
		if _, code := h.workspacePeek([]string{filepath.Base(alias)}); code == 0 {
			t.Errorf("peek alias of %s", name)
		}
	}
	ordinary := filepath.Join(home, "ordinary")
	if err := os.WriteFile(ordinary, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(ordinary, ordinary+"-copy"); err != nil {
		t.Fatal(err)
	}
	if privatePath(ordinary) {
		t.Error("unrelated hardlink blocked")
	}
}
