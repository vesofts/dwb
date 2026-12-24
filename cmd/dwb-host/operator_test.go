package main

import (
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/vesofts/dwb/internal/proto"
)

// fakeOperator serves /call on a Unix socket the way the app's operator does
// and records what it received.
type fakeOperator struct {
	dir        string
	mu         sync.Mutex
	token      string
	onAuthFail func(*fakeOperator) // runs in the handler when the token is wrong
	got        chan operatorCall
	srv        *http.Server
}

func (f *fakeOperator) setToken(tok string) {
	f.mu.Lock()
	f.token = tok
	f.mu.Unlock()
	_ = os.WriteFile(filepath.Join(f.dir, "operator.token"), []byte(tok+"\n"), 0o600)
}

func (f *fakeOperator) want() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return "Bearer " + f.token
}

func startFakeOperator(t *testing.T, reply func(operatorCall) (int, any)) *fakeOperator {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("unix socket fake")
	}
	dir, err := os.MkdirTemp("", "dwbop")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "o.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeOperator{dir: dir, token: "tok-123", got: make(chan operatorCall, 8)}
	mux := http.NewServeMux()
	mux.HandleFunc("/call", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != f.want() {
			if f.onAuthFail != nil {
				f.onAuthFail(f)
			}
			http.Error(w, `{"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		var c operatorCall
		_ = json.NewDecoder(r.Body).Decode(&c)
		f.got <- c
		status, body := reply(c)
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body)
	})
	f.srv = &http.Server{Handler: mux}
	go f.srv.Serve(ln)
	t.Cleanup(func() { f.srv.Close() })
	info, _ := json.Marshal(map[string]any{"endpoint": map[string]string{"kind": "unix", "path": sock}, "pid": os.Getpid(), "version": "test"})
	if err := os.WriteFile(filepath.Join(dir, "operator.json"), info, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "operator.token"), []byte(f.token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DWB_OPERATOR_DIR", dir)
	return f
}

func TestOperatorForwardsCallAndFiles(t *testing.T) {
	png := []byte("\x89PNG-bytes")
	f := startFakeOperator(t, func(c operatorCall) (int, any) {
		return 200, map[string]any{
			"output":    "[IMAGE] shot.png\nok",
			"exit_code": 0,
			"files":     []map[string]string{{"name": "shot.png", "data": base64.StdEncoding.EncodeToString(png)}},
		}
	})
	h := &host{code: "AB12", dir: "/work/proj"}
	pr := &proto.Request{Op: proto.OpBrowser, Args: []string{"screenshot", "e5"}, Stdin: "x", Timeout: 90}
	out, files, code := h.operator(pr)
	if code != 0 || !strings.Contains(out, "ok") {
		t.Fatalf("code %d output %q", code, out)
	}
	if len(files) != 1 || files[0].Name != "shot.png" || string(files[0].Data) != string(png) {
		t.Fatalf("files: %+v", files)
	}
	got := <-f.got
	if got.Op != proto.OpBrowser || strings.Join(got.Args, " ") != "screenshot e5" || got.Stdin != "x" ||
		got.Session != "AB12" || got.Cwd != "/work/proj" || got.Timeout != 90 {
		t.Fatalf("operator received %+v", got)
	}
}

func TestOperatorPassesExitCodeThrough(t *testing.T) {
	startFakeOperator(t, func(operatorCall) (int, any) {
		return 200, map[string]any{"output": "[DISABLED] computer use is off", "exit_code": 3}
	})
	h := &host{code: "AB12"}
	out, files, code := h.operator(&proto.Request{Op: proto.OpComputer, Args: []string{"help"}})
	if code != 3 || !strings.HasPrefix(out, "[DISABLED]") || len(files) != 0 {
		t.Fatalf("got %d %q %v", code, out, files)
	}
}

func TestOperatorDefaultTimeout(t *testing.T) {
	f := startFakeOperator(t, func(operatorCall) (int, any) {
		return 200, map[string]any{"output": "ok", "exit_code": 0}
	})
	h := &host{code: "AB12"}
	h.operator(&proto.Request{Op: proto.OpBrowser, Args: []string{"tabs"}})
	if got := <-f.got; got.Timeout != 120 {
		t.Fatalf("timeout %d, want the 120s default", got.Timeout)
	}
}

func TestOperatorMissingApp(t *testing.T) {
	t.Setenv("DWB_OPERATOR_DIR", t.TempDir())
	h := &host{code: "AB12"}
	out, files, code := h.operator(&proto.Request{Op: proto.OpBrowser, Args: []string{"tabs"}})
	if code != operatorUnavailable || !strings.HasPrefix(out, "[NO OPERATOR]") || !strings.Contains(out, "Agent control") || files != nil {
		t.Fatalf("got %d %q", code, out)
	}
}

func TestOperatorStaleEndpoint(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket")
	}
	dir := t.TempDir()
	info, _ := json.Marshal(map[string]any{"endpoint": map[string]string{"kind": "unix", "path": filepath.Join(dir, "gone.sock")}, "pid": 1})
	os.WriteFile(filepath.Join(dir, "operator.json"), info, 0o600)
	os.WriteFile(filepath.Join(dir, "operator.token"), []byte("t"), 0o600)
	t.Setenv("DWB_OPERATOR_DIR", dir)
	h := &host{code: "AB12"}
	out, _, code := h.operator(&proto.Request{Op: proto.OpComputer, Args: []string{"help"}})
	if code != operatorUnavailable || !strings.HasPrefix(out, "[NO OPERATOR]") {
		t.Fatalf("a quit app must read as unavailable, got %d %q", code, out)
	}
}

func TestOperatorServerError(t *testing.T) {
	startFakeOperator(t, func(operatorCall) (int, any) {
		return 500, map[string]any{"error": "boom"}
	})
	h := &host{code: "AB12"}
	out, _, code := h.operator(&proto.Request{Op: proto.OpBrowser, Args: []string{"tabs"}})
	if code != 1 || !strings.Contains(out, "boom") {
		t.Fatalf("server error: %d %q", code, out)
	}
}

// The app restarted between two calls and wrote a new token: the call that was
// refused is retried once with what operator.token says now.
func TestOperatorRetriesWithNewToken(t *testing.T) {
	f := startFakeOperator(t, func(operatorCall) (int, any) {
		return 200, map[string]any{"output": "done", "exit_code": 0}
	})
	f.token = "restarted-token" // the file still holds the old one
	f.onAuthFail = func(f *fakeOperator) {
		f.onAuthFail = nil
		_ = os.WriteFile(filepath.Join(f.dir, "operator.token"), []byte("restarted-token"), 0o600)
	}
	h := &host{code: "AB12"}
	out, _, code := h.operator(&proto.Request{Op: proto.OpBrowser, Args: []string{"tabs"}})
	if code != 0 || out != "done" {
		t.Fatalf("got %d %q", code, out)
	}
}

func TestOperatorTokenNeverMatches(t *testing.T) {
	f := startFakeOperator(t, func(operatorCall) (int, any) {
		return 200, map[string]any{"output": "never", "exit_code": 0}
	})
	f.setToken("a-token-the-host-does-not-have-yet")
	os.WriteFile(filepath.Join(f.dir, "operator.token"), []byte("old"), 0o600)
	h := &host{code: "AB12"}
	out, _, code := h.operator(&proto.Request{Op: proto.OpBrowser, Args: []string{"tabs"}})
	if code != operatorUnavailable || !strings.Contains(out, "did not accept") {
		t.Fatalf("got %d %q", code, out)
	}
}

func TestOperatorActivityTruncatesArgs(t *testing.T) {
	long := strings.Repeat("长", 300)
	title, arg, detail := operatorActivity(&proto.Request{Op: proto.OpComputer, Args: []string{"type_text", long}}, "a\nb\nc\nd\ne", []proto.File{{Name: "x.png"}}, 0)
	if title != "Computer" || len([]rune(arg)) > 105 {
		t.Fatalf("title %q arg length %d", title, len([]rune(arg)))
	}
	if len(detail) != 5 || detail[len(detail)-1] != "1 image(s)" {
		t.Fatalf("detail %q", detail)
	}
}
