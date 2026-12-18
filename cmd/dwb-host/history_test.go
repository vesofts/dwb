package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeHistory serves /v1/host/history from a fixed event list, keeping only
// seqs >= first (a relay whose window was trimmed).
type fakeHistory struct {
	mu      sync.Mutex
	token   string
	code    string
	first   int64
	events  []map[string]any
	fail    int // answer 500 this many times first
	failAt  int // answer 500 on this call number
	calls   int
	afters  []int64
	pageMax int
}

func (f *fakeHistory) add(kind, text string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	seq := int64(len(f.events) + 1)
	f.events = append(f.events, map[string]any{"seq": seq, "kind": kind, "text": text, "t": "2026-11-15T10:00:00Z"})
}

func (f *fakeHistory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	if r.URL.Path != "/v1/host/history" || r.Header.Get("Authorization") != "Bearer "+f.token {
		http.Error(w, "unknown session", 401)
		return
	}
	if f.failAt == f.calls {
		http.Error(w, "boom", 500)
		return
	}
	if f.fail > 0 {
		f.fail--
		http.Error(w, "boom", 500)
		return
	}
	after, _ := strconv.ParseInt(r.URL.Query().Get("after"), 10, 64)
	f.afters = append(f.afters, after)
	var out []map[string]any
	for _, e := range f.events {
		if s := e["seq"].(int64); s > after && s >= f.first {
			out = append(out, e)
		}
	}
	more := false
	if f.pageMax > 0 && len(out) > f.pageMax {
		out, more = out[:f.pageMax], true
	}
	first := f.first
	if first == 0 && len(f.events) > 0 {
		first = 1
	}
	json.NewEncoder(w).Encode(map[string]any{"code": f.code, "first": first, "last": len(f.events), "more": more, "events": out})
}

func newSyncTest(t *testing.T) (*fakeHistory, *httptest.Server, *historySync) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	f := &fakeHistory{token: "tok", code: "abcd1234"}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, srv, newHistorySync(srv.URL+"/", "abcd1234", "tok", srv.Client())
}

func readJSONL(t *testing.T, p string) []int64 {
	t.Helper()
	fh, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	var seqs []int64
	sc := bufio.NewScanner(fh)
	sc.Buffer(nil, 1<<24)
	for sc.Scan() {
		var e struct{ Seq int64 }
		if json.Unmarshal(sc.Bytes(), &e) != nil {
			t.Fatalf("bad line %q", sc.Text())
		}
		seqs = append(seqs, e.Seq)
	}
	return seqs
}

func TestHandoffPathIsRelayAndSessionScoped(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	a := handoffPath("https://a.example/dwb", "c1")
	if a != handoffPath("https://a.example/dwb/", "c1") {
		t.Fatal("trailing slash must not change the path")
	}
	if a == handoffPath("https://b.example/dwb", "c1") || a == handoffPath("https://a.example/dwb", "c2") {
		t.Fatal("relays and sessions must not share a directory")
	}
	home, _ := os.UserHomeDir()
	rel, _ := filepath.Rel(filepath.Join(home, ".dwb", "sessions"), a)
	parts := strings.Split(filepath.ToSlash(rel), "/")
	if len(parts) != 3 || len(parts[0]) != 16 || parts[1] != "c1" || parts[2] != "handoff.md" {
		t.Fatalf("unexpected layout %q", rel)
	}
	if !filepath.IsAbs(a) {
		t.Fatal("path must be absolute")
	}
	if handoffPath("https://a.example", "../x") == handoffPath("https://a.example", "x") || strings.Contains(handoffPath("https://a.example", "../x"), "..") {
		t.Fatal("code must not escape the sessions directory")
	}
}

func TestSyncIncrementalDedupAndPermissions(t *testing.T) {
	f, _, hs := newSyncTest(t)
	f.pageMax = 2
	for i := 0; i < 5; i++ {
		f.add("user", fmt.Sprintf("m%d", i))
	}
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if err := hs.syncOnce(); err != nil { // nothing new: no duplicates
		t.Fatal(err)
	}
	f.add("system", "later")
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	got := readJSONL(t, filepath.Join(hs.dir, "events.jsonl"))
	if fmt.Sprint(got) != "[1 2 3 4 5 6]" {
		t.Fatalf("events must be appended once, in order: %v", got)
	}
	if last := f.afters[len(f.afters)-1]; last != 5 {
		t.Fatalf("sync must resume after the last stored seq, asked after=%d", last)
	}
	// lost/stale state.json: the log itself still prevents duplicates
	hs.release()
	os.Remove(filepath.Join(hs.dir, "state.json"))
	hs = newHistorySync(hs.relay, hs.code, "tok", hs.http)
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if got := readJSONL(t, filepath.Join(hs.dir, "events.jsonl")); len(got) != 6 {
		t.Fatalf("replayed events duplicated: %v", got)
	}
	if runtime.GOOS != "windows" {
		home, _ := os.UserHomeDir()
		for _, d := range []string{filepath.Join(home, ".dwb"), filepath.Join(home, ".dwb", "sessions"), filepath.Dir(hs.dir), hs.dir} {
			if st, err := os.Stat(d); err != nil || st.Mode().Perm() != 0o700 {
				t.Fatalf("%s must be 0700: %v %v", d, st.Mode(), err)
			}
		}
		for _, n := range []string{"events.jsonl", "state.json", "handoff.md"} {
			if st, err := os.Stat(filepath.Join(hs.dir, n)); err != nil || st.Mode().Perm() != 0o600 {
				t.Fatalf("%s must be 0600: %v", n, err)
			}
		}
	}
	h, _ := os.ReadFile(hs.handoff())
	if !strings.Contains(string(h), "m0") || !strings.Contains(string(h), "later") || !strings.Contains(string(h), "abcd1234") {
		t.Fatalf("handoff misses content:\n%s", h)
	}
	if strings.Contains(string(h), "Bearer") || strings.Contains(string(h), ": tok") {
		t.Fatal("handoff must not contain the host token")
	}
}

func TestSyncMarksGapWhenRelayTrimmed(t *testing.T) {
	f, _, hs := newSyncTest(t)
	for i := 0; i < 10; i++ {
		f.add("user", fmt.Sprintf("m%d", i))
	}
	f.first = 7 // relay only keeps 7..10
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if len(hs.st.Gaps) != 1 || hs.st.Gaps[0] != [2]int64{1, 6} {
		t.Fatalf("gap 1..6 expected: %+v", hs.st.Gaps)
	}
	h, _ := os.ReadFile(hs.handoff())
	if !strings.Contains(string(h), "1–6") || !strings.Contains(strings.ToLower(string(h)), "gap") {
		t.Fatalf("handoff must flag the gap:\n%s", h)
	}
	// state survives a restart
	hs.release()
	hs2 := newHistorySync(hs.relay, hs.code, "tok", hs.http)
	if hs2.st.LastSeq != 10 || len(hs2.st.Gaps) != 1 {
		t.Fatalf("state not reloaded: %+v", hs2.st)
	}
}

func TestSyncErrorKeepsStateAndRetries(t *testing.T) {
	f, _, hs := newSyncTest(t)
	f.add("user", "a")
	f.fail = 1
	if err := hs.syncOnce(); err == nil {
		t.Fatal("500 must be an error")
	}
	if hs.st.LastSeq != 0 {
		t.Fatal("failed sync must not advance")
	}
	if err := hs.syncOnce(); err != nil || hs.st.LastSeq != 1 {
		t.Fatalf("retry must succeed: %v %+v", err, hs.st)
	}
	if d := nextBackoff(0); d <= 0 {
		t.Fatal("backoff must start positive")
	}
	if d := nextBackoff(historyMaxBackoff); d != historyMaxBackoff {
		t.Fatalf("backoff must cap, got %v", d)
	}
}

func TestContextAnnouncesHandoffPath(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	h := &host{shareContext: true, relay: "https://r.example", code: "c0ffee00", dir: t.TempDir()}
	out := h.collectContext()
	want := "handoff: " + handoffPath("https://r.example", "c0ffee00")
	if !strings.Contains(out, "=== [SESSION HANDOFF] ===") || !strings.Contains(out, want) {
		t.Fatalf("context must carry the handoff path:\n%s", out)
	}
}

func TestSyncPageFailureStillPersistsHandoff(t *testing.T) {
	f, _, hs := newSyncTest(t)
	f.pageMax = 2
	for i := 0; i < 5; i++ {
		f.add("user", fmt.Sprintf("m%d", i))
	}
	f.failAt = 2 // the second page fails
	if err := hs.syncOnce(); err == nil {
		t.Fatal("page failure must be reported")
	}
	data, _ := os.ReadFile(filepath.Join(hs.dir, "state.json"))
	var st historyState
	_ = json.Unmarshal(data, &st)
	if st.LastSeq != 2 {
		t.Fatalf("state must persist written progress, got %+v", st)
	}
	h, _ := os.ReadFile(hs.handoff())
	if !strings.Contains(string(h), "m1") {
		t.Fatalf("handoff must reflect written events:\n%s", h)
	}
	// handoff missing but state present: rebuilt on the next sync
	os.Remove(hs.handoff())
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if h, _ := os.ReadFile(hs.handoff()); !strings.Contains(string(h), "m4") {
		t.Fatalf("handoff not rebuilt:\n%s", h)
	}
}

func TestSyncRepairsPartialTailAndFlagsCorruptLines(t *testing.T) {
	f, _, hs := newSyncTest(t)
	for i := 0; i < 4; i++ {
		f.add("user", fmt.Sprintf("m%d", i))
	}
	if err := os.MkdirAll(hs.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	log := `{"seq":1,"kind":"user","text":"m0"}` + "\n" + "garbage\n" + `{"seq":3,"kind":"user","text":"m2"}` + "\n" + `{"seq":4,"ki`
	os.WriteFile(filepath.Join(hs.dir, "events.jsonl"), []byte(log), 0o600)
	hs.release()
	hs = newHistorySync(hs.relay, hs.code, "tok", hs.http)
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(filepath.Join(hs.dir, "events.jsonl"))
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if last := lines[len(lines)-1]; !strings.Contains(last, `"seq":4`) || !strings.HasSuffix(string(data), "\n") {
		t.Fatalf("partial tail must be cut and seq 4 refetched:\n%s", data)
	}
	for _, l := range lines {
		if strings.HasPrefix(l, `{"seq":4,"ki`) && !strings.HasSuffix(l, "}") {
			t.Fatalf("partial line survived:\n%s", data)
		}
	}
	h, _ := os.ReadFile(hs.handoff())
	s := string(h)
	if !strings.Contains(s, "unreadable") || !strings.Contains(s, "partial") {
		t.Fatalf("handoff must flag the corrupt line and the repaired tail:\n%s", s)
	}
}

func TestSyncLockRejectsSecondWriter(t *testing.T) {
	f, _, hs := newSyncTest(t)
	f.add("user", "a")
	if err := os.MkdirAll(hs.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// an empty or stale lock file left behind is not a lock by itself
	os.WriteFile(filepath.Join(hs.dir, ".lock"), nil, 0o600)
	if err := hs.syncOnce(); err != nil {
		t.Fatalf("leftover lock file must not block: %v", err)
	}
	// a second writer (own open file: same as another process) is refused
	other := newHistorySync(hs.relay, hs.code, "tok", hs.http)
	f.add("user", "b")
	if err := other.syncOnce(); !errors.Is(err, errHistoryLocked) {
		t.Fatalf("second writer must be refused, got %v", err)
	}
	if got := readJSONL(t, filepath.Join(hs.dir, "events.jsonl")); len(got) != 1 {
		t.Fatalf("refused writer must not write: %v", got)
	}
	hs.release()
	if err := other.syncOnce(); err != nil {
		t.Fatalf("lock must be free after release: %v", err)
	}
	other.release()
}

func TestFinalCancelsBackgroundSync(t *testing.T) {
	f, srv, hs := newSyncTest(t)
	f.add("user", "tail")
	var mu sync.Mutex
	first := true
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hang := first
		first = false
		mu.Unlock()
		if hang { // the background sync is stuck on a slow relay
			<-r.Context().Done()
			return
		}
		f.ServeHTTP(w, r)
	})
	hs.http = &http.Client{} // no client timeout: only cancellation can free it
	hs.start()
	time.Sleep(100 * time.Millisecond)
	start := time.Now()
	if err := hs.final(2 * time.Second); err != nil {
		t.Fatalf("final must cancel the stuck sync and finish: %v", err)
	}
	if time.Since(start) > 1500*time.Millisecond {
		t.Fatal("final waited for the stuck request instead of cancelling it")
	}
	if h, _ := os.ReadFile(hs.handoff()); !strings.Contains(string(h), "tail") {
		t.Fatal("final must capture the tail")
	}
}

func TestHandoffShowsCallText(t *testing.T) {
	f, _, hs := newSyncTest(t)
	f.mu.Lock()
	f.events = append(f.events, map[string]any{"seq": int64(1), "kind": "call", "op": "say", "text": "here is my summary"})
	f.mu.Unlock()
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if h, _ := os.ReadFile(hs.handoff()); !strings.Contains(string(h), "here is my summary") {
		t.Fatalf("call text missing:\n%s", h)
	}
}

func TestHandoffWriteFailureIsRetried(t *testing.T) {
	f, _, hs := newSyncTest(t)
	f.add("user", "old")
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	stale, _ := os.ReadFile(hs.handoff())
	os.Remove(hs.handoff())
	os.Mkdir(hs.handoff(), 0o700) // rename over a directory fails
	f.add("user", "new")
	if err := hs.syncOnce(); err == nil {
		t.Fatal("handoff write failure must be reported")
	}
	os.Remove(hs.handoff())
	os.WriteFile(hs.handoff(), stale, 0o600) // an old handoff is back
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if h, _ := os.ReadFile(hs.handoff()); !strings.Contains(string(h), "new") {
		t.Fatalf("pending handoff must be rewritten:\n%s", h)
	}
}

func TestFinalSyncIsBounded(t *testing.T) {
	f, srv, hs := newSyncTest(t)
	f.add("user", "last words")
	if err := hs.final(2 * time.Second); err != nil {
		t.Fatal(err)
	}
	if h, _ := os.ReadFile(hs.handoff()); !strings.Contains(string(h), "last words") {
		t.Fatal("final sync must capture the tail")
	}
	// a hanging relay must not block exit
	hang := make(chan struct{})
	defer close(hang)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-hang })
	start := time.Now()
	if err := hs.final(300 * time.Millisecond); err == nil {
		t.Fatal("timeout must be reported")
	}
	if time.Since(start) > 2*time.Second {
		t.Fatal("final sync not bounded")
	}
}

func TestFirstSyncRebuildsStaleHandoff(t *testing.T) {
	f, _, hs := newSyncTest(t)
	f.add("user", "first")
	f.add("user", "second")
	os.MkdirAll(hs.dir, 0o700)
	// crash after appending, before handoff was rewritten
	os.WriteFile(filepath.Join(hs.dir, "events.jsonl"), []byte(`{"seq":1,"kind":"user","text":"first"}`+"\n"+`{"seq":2,"kind":"user","text":"second"}`+"\n"), 0o600)
	os.WriteFile(hs.handoff(), []byte("# stale\n"), 0o600)
	hs = newHistorySync(hs.relay, hs.code, "tok", hs.http)
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	if h, _ := os.ReadFile(hs.handoff()); !strings.Contains(string(h), "second") {
		t.Fatalf("stale handoff kept:\n%s", h)
	}
}

func TestHandoffWordingAndSecretWarning(t *testing.T) {
	f, _, hs := newSyncTest(t)
	f.add("user", "hi")
	hs.syncOnce()
	h, _ := os.ReadFile(hs.handoff())
	s := string(h)
	if strings.Contains(s, "Full log") || !strings.Contains(s, "relay keeps only recent events") {
		t.Fatalf("log wording must not claim completeness:\n%s", s)
	}
	if !strings.Contains(s, "may contain secrets") {
		t.Fatalf("handoff must warn about secrets:\n%s", s)
	}
}

func TestSyncRedactsKnownSecrets(t *testing.T) {
	f, _, hs := newSyncTest(t)
	hs.secrets = []string{"acct-key-0123456789"}
	f.add("user", "my token is tok-host-secret and key acct-key-0123456789")
	f.add("user", `curl -H "Authorization: Bearer abcdef0123456789abcdef" -H "X-DWB-Key: k_live_9876543210"`)
	f.add("result", `{"host_token":"deadbeefdeadbeefdeadbeef","client_token":"cafebabecafebabecafe"} DWB_KEY=zzzz9999yyyy8888`)
	hs.token, f.token = "tok-host-secret", "tok-host-secret"
	if err := hs.syncOnce(); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(hs.dir, "events.jsonl"), hs.handoff()} {
		data, _ := os.ReadFile(p)
		for _, secret := range []string{"tok-host-secret", "acct-key-0123456789", "abcdef0123456789abcdef", "k_live_9876543210", "deadbeefdeadbeefdeadbeef", "cafebabecafebabecafe", "zzzz9999yyyy8888"} {
			if strings.Contains(string(data), secret) {
				t.Fatalf("%s leaks %q:\n%s", filepath.Base(p), secret, data)
			}
		}
		if !strings.Contains(string(data), "[REDACTED]") {
			t.Fatalf("%s: no redaction marker", p)
		}
	}
}

func TestSyncFailureWarnsOnceAndStatusInContext(t *testing.T) {
	f, srv, hs := newSyncTest(t)
	var warns []string
	hs.warn = func(m string) { warns = append(warns, m) }
	f.add("user", "a")
	hs.syncOnce()
	hs.note(nil)
	if st := hs.status(); !strings.Contains(st, "ok") || !strings.Contains(st, "last success") {
		t.Fatalf("status after success: %q", st)
	}
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "down", 503) })
	for i := 0; i < 3; i++ {
		hs.note(hs.syncOnce())
	}
	if len(warns) != 1 {
		t.Fatalf("one visible warning per outage, got %v", warns)
	}
	if st := hs.status(); !strings.Contains(st, "failing") || !strings.Contains(st, "last success") {
		t.Fatalf("status while failing: %q", st)
	}
	srv.Config.Handler = f
	hs.note(hs.syncOnce())
	if len(warns) != 2 {
		t.Fatalf("recovery must be reported once: %v", warns)
	}
	h := &host{shareContext: true, relay: hs.relay, code: hs.code, dir: t.TempDir(), hist: hs}
	if out := h.collectContext(); !strings.Contains(out, "last success") {
		t.Fatalf("context must show sync status:\n%s", out)
	}
}

// A timed-out final sync must not leave its goroutine writing into the
// history directory after final returns (it raced the test's TempDir
// cleanup: "directory not empty"); the lock is released too.
func TestFinalSyncTimeoutLeavesNoWriter(t *testing.T) {
	_, srv, hs := newSyncTest(t)
	hang := make(chan struct{})
	defer close(hang)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select { // a relay that hangs until the client gives up
		case <-hang:
		case <-r.Context().Done():
		}
	})
	if err := hs.final(200 * time.Millisecond); err == nil {
		t.Fatal("timeout must be reported")
	}
	if !hs.mu.TryLock() {
		t.Fatal("the final sync is still running after final returned")
	}
	hs.mu.Unlock()
	if hs.lockF != nil {
		t.Fatal("lock not released")
	}
}
