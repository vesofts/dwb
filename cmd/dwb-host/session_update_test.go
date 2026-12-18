package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

func idleHost() *host {
	return &host{bgJobs: map[int]*bgJob{}, bgSig: make(chan struct{}, 1), ui: &ui{headless: true}}
}

// An update may only stop a session that is provably idle: no agent op
// running, no background job, no open question. A dwb wait is idle.
func TestUpdateSafety(t *testing.T) {
	h := idleHost()
	if r := h.updateRefusal(); r != "" {
		t.Fatalf("idle host refused: %q", r)
	}
	h.openWait("w1") // the agent waiting for the user is idle
	if r := h.updateRefusal(); r != "" {
		t.Fatalf("waiting host refused: %q", r)
	}

	done := h.beginOp(proto.OpBash)
	if r := h.updateRefusal(); r != proto.UpdateBusy {
		t.Fatalf("running op: got %q", r)
	}
	done()

	h.bgJobs[42] = &bgJob{pid: 42, done: make(chan struct{})}
	if r := h.updateRefusal(); r != proto.UpdateBGJob {
		t.Fatalf("running bg job: got %q", r)
	}
	close(h.bgJobs[42].done) // finished jobs do not block
	if r := h.updateRefusal(); r != "" {
		t.Fatalf("finished bg job refused: %q", r)
	}

	h.ctl.asks = append(h.ctl.asks, &ask{id: "a", kind: "approval"})
	if r := h.updateRefusal(); r != proto.UpdateAsk {
		t.Fatalf("open ask: got %q", r)
	}
}

func (h *host) openWait(id string) {
	h.waitMu.Lock()
	if h.waits == nil {
		h.waits = map[string]*openWait{}
	}
	h.waits[id] = &openWait{cancel: make(chan struct{})}
	h.waitMu.Unlock()
}

// Accepting an update stops new agent ops from starting, so nothing can
// begin between the safety check and the exit.
func TestUpdateAcceptGatesNewOps(t *testing.T) {
	h := idleHost()
	out, code, stop := h.updateRequest()
	if code != 0 || !stop {
		t.Fatalf("idle update: code %d stop %v out %q", code, stop, out)
	}
	var ack proto.UpdateAck
	if err := json.Unmarshal([]byte(out), &ack); err != nil || ack.PID != os.Getpid() || ack.Version != version {
		t.Fatalf("bad ack %q: %v", out, err)
	}
	if h.beginOp(proto.OpRead) != nil {
		t.Fatal("an op started after the update was accepted")
	}
	// a repeated request while stopping is answered the same way, not refused
	if _, code, _ := h.updateRequest(); code != 0 {
		t.Fatalf("repeat update: code %d", code)
	}
}

func TestUpdateRefusedLeavesHostRunning(t *testing.T) {
	h := idleHost()
	done := h.beginOp(proto.OpEdit)
	out, code, stop := h.updateRequest()
	if stop || code != proto.UpdateRefusedExit || out != proto.UpdateBusy {
		t.Fatalf("busy: out %q code %d stop %v", out, code, stop)
	}
	done()
	if h.beginOp(proto.OpRead) == nil {
		t.Fatal("refused update must not gate ops")
	}
}

func TestUpdateRefusedWhileJobNoteUndelivered(t *testing.T) {
	h := idleHost()
	h.bgDone = []string{"pid 1 exited 0"}
	if r := h.updateRefusal(); r != proto.UpdateBGJob {
		t.Fatalf("pending job note: got %q", r)
	}
}

// An accepted update the relay did not confirm is undone: the host carries on.
func TestUpdateCancelResumesOps(t *testing.T) {
	h := idleHost()
	if _, _, stop := h.updateRequest(); !stop {
		t.Fatal("not accepted")
	}
	h.cancelUpdate()
	done := h.beginOp(proto.OpRead)
	if done == nil {
		t.Fatal("ops still gated after cancel")
	}
	done()
}

func TestBusyWhileReplySending(t *testing.T) {
	h := idleHost()
	release := h.holdBusy()
	if r := h.updateRefusal(); r != proto.UpdateBusy {
		t.Fatalf("got %q", r)
	}
	release()
}

// The daemon restarts a session without -mode: it keeps its saved mode, and
// an unknown one becomes "ask", never full access.
func TestSavedModeNeverEscalates(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := sessionName
	sessionName = "p-default"
	defer func() { sessionName = old }()
	_ = os.MkdirAll(sessionDir(), 0o700)
	if m := savedMode(); m != "ask" {
		t.Fatalf("no file: %q", m)
	}
	_ = os.WriteFile(sessionFile(), []byte(`{"relay":"r","code":"c1","host_token":"t"}`), 0o600)
	if m := savedMode(); m != "ask" {
		t.Fatalf("older file: %q", m)
	}
	h := idleHost()
	h.code, h.ctl.mode = "c1", "plan"
	h.persistMode()
	if m := savedMode(); m != "plan" {
		t.Fatalf("persisted: %q", m)
	}
	var ss savedSession
	data, _ := os.ReadFile(sessionFile())
	if json.Unmarshal(data, &ss) != nil || ss.HostToken != "t" || ss.Code != "c1" {
		t.Fatalf("token lost: %s", data)
	}
}

// The run lock, not a pid, tells the daemon whether a session process
// lives; it is taken before connecting and a second process cannot take it.
func TestRunLock(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := sessionName
	sessionName = "lk-default"
	defer func() { sessionName = old }()
	if st := sessionRunState("lk-default"); st != runUnknown {
		t.Fatalf("no lock file (an older dwb-host may run it): %v", st)
	}
	h := idleHost()
	if !h.takeRunLock() {
		t.Fatal("lock not taken")
	}
	if st := sessionRunState("lk-default"); st != runHeld {
		t.Fatalf("held lock: %v", st)
	}
	if idleHost().takeRunLock() {
		t.Fatal("second process took the run lock")
	}
	h.runLock.Close()
	if st := sessionRunState("lk-default"); st != runGone {
		t.Fatalf("released: %v", st)
	}
	if os.Getuid() != 0 {
		_ = os.Chmod(runLockPath("lk-default"), 0)
		if st := sessionRunState("lk-default"); st != runUnknown || !sessionRunning("lk-default") {
			t.Fatalf("unreadable lock must read as running: %v", st)
		}
	}
}

// A terminal session never stops for a web update: it would come back headless.
func TestUpdateRefusedForTerminalSession(t *testing.T) {
	h := idleHost()
	h.ui.headless = false
	if out, code, stop := h.updateRequest(); stop || out != proto.UpdateTerminal || code != proto.UpdateRefusedExit {
		t.Fatalf("got %q %d %v", out, code, stop)
	}
}

// A wait takes a message only when no update is accepted, holds the host
// busy until its reply is sent, and a message arriving while stopping stays
// queued (and is offered again if the update is undone).
func TestWaitTakeVersusUpdate(t *testing.T) {
	h := idleHost()
	r1 := &proto.Response{ID: "w1"}
	if msg, ok, _ := h.nextInput("hello", r1); !ok || msg != "hello" {
		t.Fatal("not taken")
	}
	if r := h.updateRefusal(); r != proto.UpdateBusy {
		t.Fatalf("taken message unsent: got %q", r)
	}
	h.inMu.Lock()
	h.releaseTakeBusyLocked(r1)
	h.inMu.Unlock()
	if _, _, stop := h.updateRequest(); !stop {
		t.Fatal("idle update refused")
	}
	r2 := &proto.Response{ID: "w2"}
	if _, ok, _ := h.nextInput("late", r2); ok {
		t.Fatal("took a message while stopping")
	}
	if len(h.front) != 1 || h.front[0].text != "late" {
		t.Fatalf("message not kept: %+v", h.front)
	}
	h.cancelUpdate()
	if msg, ok, _ := h.nextInput("", r2); !ok || msg != "late" {
		t.Fatal("kept message not offered after cancel")
	}
}

// ---- daemon side ----

type fakeProcs struct {
	mu      sync.Mutex
	running map[string]bool
	state   map[string]runState
	spawned atomic.Int32
	ids     []string
}

func (f *fakeProcs) install(h *host) {
	f.running = map[string]bool{}
	h.runStateFn = func(name string) runState {
		f.mu.Lock()
		defer f.mu.Unlock()
		if st, ok := f.state[name]; ok {
			return st
		}
		if f.running[name] {
			return runHeld
		}
		return runGone
	}
	h.spawnFn = func(dir, name, id string) (int, error) {
		f.spawned.Add(1)
		time.Sleep(20 * time.Millisecond) // widen the race window
		f.mu.Lock()
		defer f.mu.Unlock()
		f.ids = append(f.ids, id)
		return 1000 + int(f.spawned.Load()), nil
	}
}

func (f *fakeProcs) set(name string, v bool) { f.mu.Lock(); f.running[name] = v; f.mu.Unlock() }

func daemonHost(t *testing.T) (*host, string, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.MkdirAll(sessionDir(), 0o700)
	dir := t.TempDir()
	name := "proj-default"
	if err := os.WriteFile(filepath.Join(sessionDir(), name+".json"), []byte(`{"code":"c1","host_token":"t"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	h := idleHost()
	h.daemon = true
	h.restartPoll = 5 * time.Millisecond
	h.restartWait = 100 * time.Millisecond
	return h, dir, name
}

func restartReq(dir, name, id string) *proto.Request {
	return &proto.Request{Op: proto.OpRestart, Args: []string{proto.RestartStart, dir, name, "77", id}}
}

// Concurrent and repeated wakes start the session once.
func TestWakeIdempotent(t *testing.T) {
	h, dir, name := daemonHost(t)
	var f fakeProcs
	f.install(h)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, code := h.wakeSession([]string{dir, name}); code != 0 {
				t.Errorf("wake: %d %s", code, out)
			}
		}()
	}
	wg.Wait()
	if _, code := h.wakeSession([]string{dir, name}); code != 0 {
		t.Fatal("repeat wake failed")
	}
	if n := f.spawned.Load(); n != 1 {
		t.Fatalf("spawned %d times, want 1", n)
	}
}

func TestWakeSkipsRunningSession(t *testing.T) {
	h, dir, name := daemonHost(t)
	var f fakeProcs
	f.install(h)
	f.set(name, true)
	if _, code := h.wakeSession([]string{dir, name}); code != 0 || f.spawned.Load() != 0 {
		t.Fatal("woke a session whose process runs")
	}
}

// restart waits for the old process to go by itself; it never kills it.
func TestRestartNeverKills(t *testing.T) {
	h, dir, name := daemonHost(t)
	var f fakeProcs
	f.install(h)
	f.set(name, true)
	out, code := h.daemonOp(restartReq(dir, name, "u1"))
	if code == 0 || out != proto.UpdateStillRunning {
		t.Fatalf("got %d %q, want still_running", code, out)
	}
	if f.spawned.Load() != 0 {
		t.Fatal("spawned while the old process runs")
	}
}

func TestRestartAfterExitIdempotent(t *testing.T) {
	h, dir, name := daemonHost(t)
	var f fakeProcs
	f.install(h)
	f.set(name, true)
	go func() { time.Sleep(30 * time.Millisecond); f.set(name, false) }()
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if out, code := h.daemonOp(restartReq(dir, name, "u1")); code != 0 {
				t.Errorf("restart: %d %s", code, out)
			}
		}()
	}
	wg.Wait()
	f.set(name, true) // the new process holds the lock now: a repeat is still fine
	if _, code := h.daemonOp(restartReq(dir, name, "u1")); code != 0 {
		t.Fatal("repeat of the same update failed")
	}
	if n := f.spawned.Load(); n != 1 || f.ids[0] != "u1" {
		t.Fatalf("spawned %d %v, want once with u1", n, f.ids)
	}
}

func TestRestartBadArgs(t *testing.T) {
	h, dir, _ := daemonHost(t)
	var f fakeProcs
	f.install(h)
	for _, args := range [][]string{
		{proto.RestartStart, dir, "nope", "77", "u"},
		{proto.RestartStart, dir, "../x", "77", "u"},
		{proto.RestartStart, dir, "_daemon", "77", "u"},
		{proto.RestartStart, dir, "proj-default", "77"}, // no update id
	} {
		if _, code := h.daemonOp(&proto.Request{Op: proto.OpRestart, Args: args}); code == 0 {
			t.Fatalf("accepted %v", args)
		}
	}
	if f.spawned.Load() != 0 {
		t.Fatal("spawned")
	}
}

// prepare makes the binary on disk report the wanted version before any
// session is stopped.
func TestRestartPrepare(t *testing.T) {
	h, _, _ := daemonHost(t)
	disk := "vold"
	h.probeFn = func(string) (string, error) { return disk, nil }
	installs := 0
	h.installFn = func(want string) error { installs++; disk = want; return nil }
	if out, code := h.daemonOp(&proto.Request{Op: proto.OpRestart, Args: []string{proto.RestartPrepare, "vnew"}}); code != 0 {
		t.Fatalf("prepare: %d %s", code, out)
	}
	if installs != 1 || disk != "vnew" {
		t.Fatalf("installs %d disk %s", installs, disk)
	}
	if _, code := h.daemonOp(&proto.Request{Op: proto.OpRestart, Args: []string{proto.RestartPrepare, "vnew"}}); code != 0 || installs != 1 {
		t.Fatal("prepare should be a no-op when the binary is current")
	}
	h.installFn = func(string) error { return errors.New("checksum mismatch") }
	if out, code := h.daemonOp(&proto.Request{Op: proto.OpRestart, Args: []string{proto.RestartPrepare, "vnewer"}}); code == 0 || out == "" {
		t.Fatal("failed install must fail prepare")
	}
	h.installFn = func(want string) error { return nil } // installed, but reports something else
	if _, code := h.daemonOp(&proto.Request{Op: proto.OpRestart, Args: []string{proto.RestartPrepare, "vnewest"}}); code == 0 {
		t.Fatal("prepare must confirm the version on disk")
	}
}

// No lock file: an older dwb-host may still run the session; wake refuses
// rather than start a second process with the same token.
func TestWakeRefusesUnlockedOldSession(t *testing.T) {
	h, dir, name := daemonHost(t)
	var f fakeProcs
	f.install(h)
	f.state = map[string]runState{name: runUnknown}
	if out, code := h.wakeSession([]string{dir, name}); code == 0 || !strings.Contains(out, "older dwb-host") {
		t.Fatalf("got %d %q", code, out)
	}
	if f.spawned.Load() != 0 {
		t.Fatal("spawned")
	}
	f.state = nil // a session whose lock file exists and is free: wakes
	if _, code := h.wakeSession([]string{dir, name}); code != 0 || f.spawned.Load() != 1 {
		t.Fatal("exited session not woken")
	}
}

// Real lock files: a wake after an exited new-build process works.
func TestWakeAfterExitedLockingProcess(t *testing.T) {
	h, dir, name := daemonHost(t)
	old := sessionName
	sessionName = name
	defer func() { sessionName = old }()
	s := idleHost()
	if !s.takeRunLock() {
		t.Fatal("lock")
	}
	spawned := 0
	h.spawnFn = func(string, string, string) (int, error) { spawned++; return 1, nil }
	if _, code := h.wakeSession([]string{dir, name}); code != 0 || spawned != 0 {
		t.Fatal("must not spawn while held")
	}
	h.children = nil
	s.runLock.Close()
	if _, code := h.wakeSession([]string{dir, name}); code != 0 || spawned != 1 {
		t.Fatalf("after exit: spawned %d", spawned)
	}
}

// -new -name: the saved credentials go only once the run lock is ours.
func TestNewKeepsCredentialsOfRunningSession(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	old := sessionName
	sessionName = "n-default"
	defer func() { sessionName = old }()
	_ = os.MkdirAll(sessionDir(), 0o700)
	_ = os.WriteFile(sessionFile(), []byte(`{"code":"c","host_token":"t"}`), 0o600)
	running := idleHost()
	if !running.takeRunLock() {
		t.Fatal("lock")
	}
	if idleHost().claimSession(true) {
		t.Fatal("claimed a running session")
	}
	if _, err := os.Stat(sessionFile()); err != nil {
		t.Fatal("credentials of the running session were removed")
	}
	running.runLock.Close()
	if !idleHost().claimSession(true) {
		t.Fatal("claim after exit failed")
	}
	if _, err := os.Stat(sessionFile()); !os.IsNotExist(err) {
		t.Fatal("-new must drop the old credentials once locked")
	}
}
