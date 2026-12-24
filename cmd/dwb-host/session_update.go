package main

// Explicit updates of a running session from the web console.
//
// The relay asks the machine daemon to put the new binary on disk
// (OpRestart prepare), then asks the session's dwb-host to stop if, and only
// if, it is idle (OpUpdate), then asks the daemon to start the session again
// (OpRestart start) once the old process has exited by itself. The restarted
// process resumes its saved session: same relay code, same host token. No
// step ever kills a process.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

// beginOp registers an agent op as running; the returned func ends it. nil
// means the host accepted an update and is about to exit: the op must not
// start (the relay replays it to the restarted process, or reports it lost).
func (h *host) beginOp(op string) func() {
	h.opMu.Lock()
	defer h.opMu.Unlock()
	if h.stopping {
		return nil
	}
	if op == proto.OpWait { // waiting for the user is idle
		return func() {}
	}
	h.activeOps++
	return func() {
		h.opMu.Lock()
		h.activeOps--
		h.opMu.Unlock()
	}
}

// holdBusy marks the host busy (no update) until the returned func runs,
// even while stopping: for replies that already carry taken messages.
func (h *host) holdBusy() func() {
	h.opMu.Lock()
	h.activeOps++
	h.opMu.Unlock()
	return func() {
		h.opMu.Lock()
		h.activeOps--
		h.opMu.Unlock()
	}
}

// cancelUpdate undoes an accepted update whose acknowledgement the relay did
// not confirm: the host keeps running rather than stop unnoticed.
func (h *host) cancelUpdate() {
	h.opMu.Lock()
	h.stopping = false
	h.opMu.Unlock()
	h.inMu.Lock() // waits that left messages queued while stopping: look again
	if h.frontSig != nil {
		close(h.frontSig)
		h.frontSig = nil
	}
	h.inMu.Unlock()
	dbg("update not confirmed by the relay: carrying on")
}

// updateRefusalLocked: why the host may not stop now, "" when it is idle.
// Called with h.opMu held.
func (h *host) updateRefusalLocked() string {
	if h.activeOps > 0 {
		return proto.UpdateBusy
	}
	h.bgMu.Lock()
	if len(h.bgDone) > 0 { // finished, but the agent has not been told yet
		h.bgMu.Unlock()
		return proto.UpdateBGJob
	}
	for _, j := range h.bgJobs {
		select {
		case <-j.done:
		default:
			h.bgMu.Unlock()
			return proto.UpdateBGJob
		}
	}
	h.bgMu.Unlock()
	h.ctl.mu.Lock()
	asks := len(h.ctl.asks)
	h.ctl.mu.Unlock()
	if asks > 0 {
		return proto.UpdateAsk
	}
	return ""
}

func (h *host) updateRefusal() string {
	h.opMu.Lock()
	defer h.opMu.Unlock()
	return h.updateRefusalLocked()
}

// updateRequest answers OpUpdate. stop: the caller sends the answer, then exits.
func (h *host) updateRequest() (out string, code int, stop bool) {
	if !h.ui.headless { // a terminal session would come back headless: never
		return proto.UpdateTerminal, proto.UpdateRefusedExit, false
	}
	h.opMu.Lock()
	if !h.stopping {
		if r := h.updateRefusalLocked(); r != "" {
			h.opMu.Unlock()
			return r, proto.UpdateRefusedExit, false
		}
		h.stopping = true
	}
	h.opMu.Unlock()
	data, _ := json.Marshal(proto.UpdateAck{PID: os.Getpid(), Version: version})
	return string(data), 0, true
}

// stopForUpdate exits after an accepted update, keeping the saved session.
func (h *host) stopForUpdate() {
	h.ui.print(cDim + "⏺ " + L("Restarting for an update requested in the web console; the session is kept.") + cReset)
	h.ui.restore()
	h.finalHistory()
	if h.exitFn != nil {
		h.exitFn(0)
		return
	}
	os.Exit(0)
}

// ---- session mode and run lock ----

// updateIDEnv carries the update id from the daemon to the restarted process.
const updateIDEnv = "DWB_UPDATE_ID"

func readSaved() (savedSession, bool) {
	var ss savedSession
	data, err := os.ReadFile(sessionFile())
	return ss, err == nil && json.Unmarshal(data, &ss) == nil
}

// savedMode is the permission mode the saved session last had; "ask" when it
// is unknown (an older session file), never silently full access.
func savedMode() string {
	if ss, ok := readSaved(); ok && modeNames[ss.Mode] != "" {
		return ss.Mode
	}
	return "ask"
}

// persistMode records the current mode in the saved session file.
func (h *host) persistMode() {
	if h.daemon || h.code == "" {
		return
	}
	ss, ok := readSaved()
	if !ok || ss.Code != h.code {
		return
	}
	ss.Mode = h.mode()
	if data, err := json.Marshal(ss); err == nil {
		tmp := sessionFile() + ".tmp"
		if os.WriteFile(tmp, data, 0o600) == nil {
			_ = os.Rename(tmp, sessionFile())
		}
	}
}

func runLockPath(name string) string { return filepath.Join(sessionDir(), name+".lock") }

// takeRunLock takes the session's run lock before the session connects and
// holds it for the life of the process: the daemon tells a running session
// from a gone one by it, not by pid (pids are reused), and a second process
// for the same session refuses to start. The OS drops it at exit.
func (h *host) takeRunLock() bool {
	if h.daemon {
		return true
	}
	_ = os.MkdirAll(sessionDir(), 0o700)
	f, err := os.OpenFile(runLockPath(sessionName), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	for i := 0; i < 40; i++ { // a daemon probe holds it for an instant
		busy, err := tryLockFile(f)
		if err == nil && !busy {
			h.runLock = f
			return true
		}
		if err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	f.Close()
	return false
}

// claimSession takes the run lock and only then, for -new -name, drops the
// saved credentials: never those of a process still running that session.
func (h *host) claimSession(discardSaved bool) bool {
	if !h.takeRunLock() {
		return false
	}
	if discardSaved {
		_ = os.Remove(sessionFile())
	}
	return true
}

type runState int

const (
	runGone    runState = iota // nobody holds the run lock
	runHeld                    // a process holds it
	runUnknown                 // the lock could not be checked: treat as running
)

// sessionRunState probes the session's run lock.
func sessionRunState(name string) runState {
	f, err := os.OpenFile(runLockPath(name), os.O_RDWR, 0o600)
	if err != nil { // no lock file: last run by an older dwb-host, which may still run
		return runUnknown
	}
	defer f.Close() // closing drops a lock we took
	busy, err := tryLockFile(f)
	switch {
	case err != nil:
		return runUnknown
	case busy:
		return runHeld
	}
	return runGone
}

// sessionRunning: conservatively, anything but a provably free lock.
func sessionRunning(name string) bool { return sessionRunState(name) != runGone }

// takeBusyLocked: a wait takes a message only while no update is accepted,
// and counts as busy until its reply is sent (releaseTakeBusyLocked from
// send). h.inMu held; lock order inMu -> opMu.
func (h *host) takeBusyLocked(resp *proto.Response) bool {
	if resp == nil {
		return true
	}
	if h.takeBusy[resp] {
		return true
	}
	h.opMu.Lock()
	defer h.opMu.Unlock()
	if h.stopping {
		return false
	}
	h.activeOps++
	if h.takeBusy == nil {
		h.takeBusy = map[*proto.Response]bool{}
	}
	h.takeBusy[resp] = true
	return true
}

func (h *host) releaseTakeBusyLocked(resp *proto.Response) {
	if !h.takeBusy[resp] {
		return
	}
	delete(h.takeBusy, resp)
	h.opMu.Lock()
	h.activeOps--
	h.opMu.Unlock()
}

// ---- daemon: managed session processes ----

func (h *host) runState(name string) runState {
	if h.runStateFn != nil {
		return h.runStateFn(name)
	}
	return sessionRunState(name)
}

func (h *host) running(name string) bool { return h.runState(name) != runGone }

func (h *host) spawn(dir, name, updateID string) (int, error) {
	if h.spawnFn != nil {
		return h.spawnFn(dir, name, updateID)
	}
	cmd, err := h.spawnSession(dir, name, "", "", true, updateID)
	if err != nil {
		return 0, err
	}
	if h.eng != nil {
		h.eng.add(name, cmd.Process.Pid)
	}
	return cmd.Process.Pid, nil
}

// sessionLock serialises wake and restart per session name.
func (h *host) sessionLock(name string) func() {
	h.restartMu.Lock()
	if h.nameLocks == nil {
		h.nameLocks = map[string]chan struct{}{}
	}
	l := h.nameLocks[name]
	if l == nil {
		l = make(chan struct{}, 1)
		h.nameLocks[name] = l
	}
	h.restartMu.Unlock()
	l <- struct{}{}
	return func() { <-l }
}

// spawned is a session process this daemon started.
type spawned struct {
	at       time.Time
	updateID string
}

// childStarting: a process started for name moments ago, still before it
// could take its run lock. Bounded in time, so a reused pid cannot matter.
func (h *host) recentChild(name string) (spawned, bool) {
	h.restartMu.Lock()
	c, ok := h.children[name]
	h.restartMu.Unlock()
	return c, ok && time.Since(c.at) < childGrace
}

const childGrace = 15 * time.Second

func (h *host) setChild(name, updateID string) {
	h.restartMu.Lock()
	if h.children == nil {
		h.children = map[string]spawned{}
	}
	h.children[name] = spawned{at: time.Now(), updateID: updateID}
	h.restartMu.Unlock()
}

// savedSessionArgs validates [dir, name] of a session this machine saved.
func (h *host) savedSessionArgs(dirArg, nameArg string) (string, string, string, int) {
	if dirArg == "" || nameArg == "" || filepath.Base(nameArg) != nameArg || nameArg == "." || nameArg == ".." || nameArg == "_daemon" {
		return "", "", "dir and name needed", 2
	}
	dir, name := h.abs(dirArg), nameArg
	if _, err := os.Stat(filepath.Join(sessionDir(), name+".json")); err != nil {
		return "", "", "this machine has no saved session " + name + " (it was started by another user account or removed)", 1
	}
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "", "", "the session directory is gone: " + dir, 1
	}
	return dir, name, "", 0
}

// wakeSession: Args [dir, name]. Restarts a saved session (one this machine
// ran before) as a headless dwb-host, so the web console can talk to it
// again. It resumes the same relay session; nothing new is registered.
// Concurrent and repeated wakes start it once.
func (h *host) wakeSession(args []string) (string, int) {
	if len(args) < 2 {
		return "wake: dir and name needed", 2
	}
	dir, name, msg, code := h.savedSessionArgs(args[0], args[1])
	if code != 0 {
		return msg, code
	}
	defer h.sessionLock(name)()
	if _, ok := h.recentChild(name); ok {
		return "started", 0
	}
	switch h.runState(name) {
	case runHeld:
		return "started", 0
	case runUnknown:
		return "session " + name + " was last run by an older dwb-host (or its lock cannot be checked), so it cannot be confirmed stopped; run dwb-host in its directory to resume it", 1
	}
	if _, err := h.spawn(dir, name, ""); err != nil {
		return err.Error(), 1
	}
	h.setChild(name, "")
	return "started", 0
}

func (h *host) restartOp(args []string) (string, int) {
	if len(args) == 0 {
		return "restart: action needed", 2
	}
	switch args[0] {
	case proto.RestartPrepare:
		if len(args) < 2 || args[1] == "" {
			return "restart prepare: version needed", 2
		}
		if len(args) >= 5 {
			dir, name, msg, code := h.savedSessionArgs(args[2], args[3])
			if code != 0 {
				return msg, code
			}
			var ss savedSession
			data, err := os.ReadFile(filepath.Join(sessionDir(), name+".json"))
			if err != nil || json.Unmarshal(data, &ss) != nil || ss.Code != args[4] || ss.Relay != h.relay || ss.HostToken == "" || ss.Dir != dir || privatePath(dir) || h.runState(name) != runHeld {
				return "cannot confirm managed session", 1
			}
		}
		return h.prepareBinary(args[1])
	case proto.RestartStart:
		if len(args) < 5 || args[4] == "" {
			return "restart start: dir, name, pid and update id needed", 2
		}
		dir, name, msg, code := h.savedSessionArgs(args[1], args[2])
		if code != 0 {
			return msg, code
		}
		return h.restartSession(dir, name, args[4])
	}
	return "restart: unknown action " + args[0], 2
}

// restartSession waits until the session's process is gone by itself (its
// run lock is free), then starts the session from the binary on disk with
// the update id. Never kills: if the process is still there after the wait,
// it says so and changes nothing. A repeat for the same id is a no-op.
func (h *host) restartSession(dir, name, updateID string) (string, int) {
	defer h.sessionLock(name)()
	h.restartMu.Lock()
	c, ok := h.children[name]
	h.restartMu.Unlock()
	if ok && c.updateID == updateID {
		return "started", 0
	}
	poll, wait := h.restartPoll, h.restartWait
	if poll == 0 {
		poll = 100 * time.Millisecond
	}
	if wait == 0 {
		wait = 20 * time.Second
	}
	for deadline := time.Now().Add(wait); h.running(name); {
		if time.Now().After(deadline) {
			return proto.UpdateStillRunning, 1
		}
		time.Sleep(poll)
	}
	if _, err := h.spawn(dir, name, updateID); err != nil {
		return err.Error(), 1
	}
	h.setChild(name, updateID)
	return "started", 0
}

// prepareBinary must confirm the relay version before asking a session to stop.
func (h *host) prepareBinary(want string) (string, int) {
	if h.probeFn == nil && h.installFn == nil {
		if !h.updatesEnabled() || want == "" {
			return "host updates require an enabled HTTPS relay", 1
		}
		if _, err := h.syncRelease(want); err != nil {
			return err.Error(), 1
		}
		return "ready", 0
	}
	exe, err := os.Executable()
	if err != nil {
		return err.Error(), 1
	}
	if p, err := filepath.EvalSymlinks(exe); err == nil {
		exe = p
	}
	probe := h.probeFn
	if probe == nil {
		probe = probeVersion
	}
	if got, err := probe(exe); err == nil && got == want {
		return "ready", 0
	}
	install := h.installFn
	if install == nil {
		return "host installer unavailable", 1
	}
	if err := install(want); err != nil {
		return "could not install dwb-host " + want + ": " + err.Error(), 1
	}
	got, err := probe(exe)
	if err != nil {
		return "the installed dwb-host does not run: " + err.Error(), 1
	}
	if got != want {
		return fmt.Sprintf("the installed dwb-host reports %q, expected %q", got, want), 1
	}
	return "ready", 0
}
