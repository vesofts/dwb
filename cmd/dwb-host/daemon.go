package main

// Daemon mode (dwb-host -daemon): the machine's agent for the web console.
// It registers the machine under the user's account and serves two requests:
// list a directory, and start a new session in a directory (a headless
// dwb-host driven from the web console).

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/vesofts/dwb/internal/joinprompt"
	"github.com/vesofts/dwb/internal/proto"
)

func (h *host) runDaemon() {
	if h.key == "" {
		fmt.Println(L("[dwb-host] -daemon needs your account key: dwb-host -daemon -key <key from the web console>"))
		os.Exit(2)
	}
	h.daemon = true
	h.ui.headless = true
	hn, _ := os.Hostname()
	sessionName = "_daemon"
	h.connect(false)
	fmt.Printf(L("[dwb-host] daemon for %s is online: open the web console to browse this machine and start sessions.\n"), hn)
	h.loop()
}

type dirEntry struct {
	Name string    `json:"name"`
	Dir  bool      `json:"dir"`
	Size int64     `json:"size"`
	Mod  time.Time `json:"mod"`
}

const maxEntries = 1000

func (h *host) daemonOp(pr *proto.Request) (string, int) {
	switch pr.Op {
	case proto.OpPing:
		return "pong", 0
	case proto.OpList:
		return h.list(pr.Args)
	case proto.OpStart:
		return h.startSession(pr.Args)
	case proto.OpWake:
		return h.wakeSession(pr.Args)
	case proto.OpRestart:
		return h.restartOp(pr.Args)
	}
	return "unknown op " + pr.Op, 2
}

// list: Args [path, "-a"?] -> JSON {path, parent, home, entries}
func (h *host) list(args []string) (string, int) {
	home, _ := os.UserHomeDir()
	p, hidden := home, false
	for _, a := range args {
		if a == "-a" {
			hidden = true
		} else if a != "" {
			p = h.abs(a)
		}
	}
	p = filepath.Clean(p)
	if privatePath(p) {
		return "private host state", 1
	}
	des, err := os.ReadDir(p)
	if err != nil {
		return err.Error(), 1
	}
	out := struct {
		Path    string     `json:"path"`
		Parent  string     `json:"parent"`
		Home    string     `json:"home"`
		Sep     string     `json:"sep"`
		Entries []dirEntry `json:"entries"`
		More    int        `json:"more,omitempty"`
	}{Path: p, Parent: filepath.Dir(p), Home: home, Sep: string(filepath.Separator), Entries: []dirEntry{}}
	for _, de := range des {
		if !hidden && strings.HasPrefix(de.Name(), ".") {
			continue
		}
		if len(out.Entries) >= maxEntries {
			out.More++
			continue
		}
		e := dirEntry{Name: de.Name(), Dir: de.IsDir()}
		if fi, err := de.Info(); err == nil {
			e.Size, e.Mod = fi.Size(), fi.ModTime()
			if fi.Mode()&os.ModeSymlink != 0 {
				if st, err := os.Stat(filepath.Join(p, de.Name())); err == nil {
					e.Dir = st.IsDir()
				}
			}
		}
		out.Entries = append(out.Entries, e)
	}
	sort.Slice(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.Dir != b.Dir {
			return a.Dir
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	data, _ := json.Marshal(out)
	return string(data), 0
}

// startSession: Args [dir, name, group, mode, lang?]. Old four-argument
// requests retain the host's language; a supplied language applies only to
// this response, never the daemon's global language.
// -> JSON {name, code, join}. The session runs as a detached headless
// dwb-host; its log is ~/.dwb-host/logs/session-<name>.log.
func (h *host) startSession(args []string) (string, int) {
	for len(args) < 4 {
		args = append(args, "")
	}
	if args[3] == "" {
		args[3] = h.childMode(defaultMode)
	}
	if !allowedMode(args[3], h.ceiling()) {
		return "invalid mode or above local permission limit", 2
	}
	dir, name, group := h.abs(args[0]), strings.TrimSpace(args[1]), strings.TrimSpace(args[2])
	if st, err := os.Stat(dir); err != nil || !st.IsDir() {
		return "not a directory: " + dir, 1
	}
	folder := filepath.Base(dir)
	if name == "" {
		name = nextFreeName(folder)
		if _, err := os.Stat(filepath.Join(sessionDir(), folder+"-default.json")); os.IsNotExist(err) {
			name = folder + "-default"
		}
	} else {
		if filepath.Base(name) != name || name == "." || name == ".." {
			return "invalid session name", 2
		}
		name = resolveName(folder, name)
	}
	file := filepath.Join(sessionDir(), filepath.Base(name)+".json")
	if _, err := os.Stat(file); err == nil {
		return "a session named " + name + " already exists on this machine; pick another name", 1
	}
	timeout := ""
	if len(args) > 5 {
		timeout = args[5]
	}
	cmd, err := h.spawnSession(dir, name, group, args[3], false, "", timeout)
	if err != nil {
		return err.Error(), 1
	}
	if h.eng != nil { // the app tracks sessions it can stop later
		h.eng.add(name, cmd.Process.Pid)
	}
	// the new dwb-host saves its session file right after registering
	for i := 0; i < 60; i++ {
		time.Sleep(250 * time.Millisecond)
		var ss savedSession
		if data, err := os.ReadFile(file); err == nil && json.Unmarshal(data, &ss) == nil && ss.Code != "" {
			out, _ := json.Marshal(map[string]string{"name": name, "code": ss.Code, "join": startJoinMessage(args, h.relay, ss.Code)})
			return string(out), 0
		}
		if cmd.ProcessState != nil {
			break
		}
	}
	tail, _ := os.ReadFile(filepath.Join(filepath.Dir(sessionDir()), "logs", "session-"+filepath.Base(name)+".log"))
	return "the session did not start: " + strings.TrimSpace(lastLines(string(tail), 5)), 1
}

// startJoinMessage keeps legacy OpStart requests compatible and does not
// mutate the daemon language when different clients request different locales.
func startJoinMessage(args []string, relay, code string) string {
	promptLang := lang
	if len(args) > 4 && strings.TrimSpace(args[4]) != "" {
		promptLang = args[4]
	}
	return joinprompt.Message(promptLang, relay, code)
}

func (h *host) childMode(saved string) string {
	if modeNames[saved] == "" {
		saved = defaultMode
	}
	if maximum := h.ceiling(); !allowedMode(saved, maximum) {
		return maximum
	}
	return saved
}

// sessionArgs is the command line of a headless session started by this
// daemon: the session starts in mode and inherits the daemon's ceiling.
func (h *host) sessionArgs(dir, name, group, mode string) []string {
	return []string{"-relay", h.relay, "-dir", dir, "-name", name, "-group", group, "-headless", "-mode", mode, "-max-mode", h.ceiling()}
}

// spawnSession starts a detached headless dwb-host for the named session and
// returns the running command (its output goes to the session log file).
func (h *host) spawnSession(dir, name, group, mode string, noUpdate bool, updateID string, timeout ...string) (*exec.Cmd, error) {
	if privatePath(dir) {
		return nil, os.ErrPermission
	}
	if mode == "" { // Wake/restart: saved settings never override local policy.
		var ss savedSession
		data, err := os.ReadFile(filepath.Join(sessionDir(), filepath.Base(name)+".json"))
		if err != nil {
			return nil, err
		}
		if err = json.Unmarshal(data, &ss); err != nil {
			return nil, err
		}
		mode = h.childMode(ss.Mode)
	}
	if !allowedMode(mode, h.ceiling()) {
		return nil, fmt.Errorf("invalid mode or above local permission limit")
	}
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}
	logDir := filepath.Join(filepath.Dir(sessionDir()), "logs")
	_ = os.MkdirAll(logDir, 0o700)
	logf, err := os.OpenFile(filepath.Join(logDir, "session-"+filepath.Base(name)+".log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	defer logf.Close()
	args := h.sessionArgs(dir, name, group, mode)
	if h.shareContext {
		args = append(args, "-share-context")
	}
	if noUpdate && updateID == "" {
		args = append(args, "-no-update")
	}
	if len(timeout) > 0 && timeout[0] != "" {
		args = append(args, "-offline-timeout-seconds", timeout[0])
	}
	cmd := exec.Command(self, args...)
	cmd.Env = append(os.Environ(), "DWB_KEY="+h.key)
	if updateID != "" {
		cmd.Env = append(cmd.Env, updateIDEnv+"="+updateID)
	}
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, logf, logf
	cmd.SysProcAttr = detachAttr()
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	go cmd.Wait()
	return cmd, nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
