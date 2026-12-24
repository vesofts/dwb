package main

// App mode (dwb-host -app): the engine of the DWB desktop app. Like -daemon
// it registers the machine under the user's account, and serves a local
// control endpoint (Unix socket on Unix, user-restricted named pipe on Windows)
// for engine status and local session lifecycle. A bearer token in engine.json
// provides an additional authorization check.

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

// engineState tracks the headless dwb-host session processes this engine
// started, so the app can stop them and refuse an unforced shutdown.
type engineState struct {
	mu       sync.Mutex
	children map[string]int // session name -> pid
	started  time.Time
}

func newEngineState() *engineState {
	return &engineState{children: map[string]int{}, started: time.Now()}
}

func (e *engineState) add(name string, pid int) {
	e.mu.Lock()
	e.children[name] = pid
	e.mu.Unlock()
}

func (e *engineState) forget(name string) {
	e.mu.Lock()
	delete(e.children, name)
	e.mu.Unlock()
}

// alive reports whether the named child process is still running.
func (e *engineState) alive(name string) (int, bool) {
	e.mu.Lock()
	pid, ok := e.children[name]
	e.mu.Unlock()
	if !ok || !pidAlive(pid) {
		return pid, false
	}
	return pid, true
}

func (e *engineState) running() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, pid := range e.children {
		if pidAlive(pid) {
			n++
		}
	}
	return n
}

// stop terminates a child's whole process tree (the headless dwb-host may
// run grandchildren like shell jobs), waits for exit, then force-kills after
// a grace period so shutdown cannot leave an untracked process behind.
func (e *engineState) stop(name string) bool {
	e.mu.Lock()
	pid, ok := e.children[name]
	e.mu.Unlock()
	if !ok {
		return false
	}
	stopAndWait(pid)
	e.forget(name)
	return true
}

func (e *engineState) stopAll() {
	e.mu.Lock()
	pids := make([]int, 0, len(e.children))
	for _, pid := range e.children {
		pids = append(pids, pid)
	}
	e.children = map[string]int{}
	e.mu.Unlock()

	// Signal all sessions before waiting, so shutdown time does not grow with
	// the number of running sessions.
	for _, pid := range pids {
		if pidAlive(pid) {
			killTree(pid, false)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		alive := false
		for _, pid := range pids {
			alive = alive || pidAlive(pid)
		}
		if !alive {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	for _, pid := range pids {
		if pidAlive(pid) {
			killTree(pid, true)
		}
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		alive := false
		for _, pid := range pids {
			alive = alive || pidAlive(pid)
		}
		if !alive {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

func stopAndWait(pid int) {
	if !pidAlive(pid) {
		return
	}
	killTree(pid, false)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !pidAlive(pid) {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	if pidAlive(pid) {
		killTree(pid, true)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && pidAlive(pid) {
		time.Sleep(100 * time.Millisecond)
	}
}

func appDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dwb-host", "app")
}

func engineFile(name string) string { return filepath.Join(appDir(), name) }

// runApp is the -app entry: machine registration plus the local control API.
func (h *host) runApp() {
	os.Setenv("DWB_NO_UPDATE", "1") // updates ship with the app bundle
	if h.key == "" {
		fmt.Println(L("[dwb-host] -app needs your account key: dwb-host -app -key <key from the console>"))
		os.Exit(2)
	}
	h.daemon = true
	h.ui.headless = true
	// The desktop app passes its account key directly. Do not write it to the
	// shared CLI key file (~/.dwb-host/key), which may belong to another login.
	h.newKey = false
	h.eng = newEngineState()
	hn, _ := os.Hostname()
	sessionName = "_daemon"
	h.connect(false)
	sock, err := h.startControlAPI()
	if err != nil {
		fmt.Println(L("[dwb-host] engine control API failed: ") + err.Error())
		os.Exit(1)
	}
	fmt.Printf(L("[dwb-host] engine for %s is online: control %s\n"), hn, sock)
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, termSignals()...)
		<-c
		h.eng.stopAll()
		cleanupControl(controlEndpoint())
		_ = os.Remove(engineFile("engine.json"))
		os.Exit(0)
	}()
	h.loop()
}

// startControlAPI serves the engine's control endpoints on a Unix socket and
// writes engine.json (socket path, bearer token, pid) for the app to find.
func (h *host) startControlAPI() (string, error) {
	dir := appDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	// refuse to take over a live engine
	if data, err := os.ReadFile(engineFile("engine.json")); err == nil {
		var old struct {
			Pid int `json:"pid"`
		}
		if json.Unmarshal(data, &old) == nil && old.Pid != 0 && old.Pid != os.Getpid() && pidAlive(old.Pid) {
			return "", fmt.Errorf("an engine is already running (pid %d)", old.Pid)
		}
	}
	endpoint := controlEndpoint()
	tok := proto.RandHex(24)
	meta, _ := json.Marshal(map[string]any{
		"socket": endpoint, "token": tok, "pid": os.Getpid(), "version": version, "started": h.eng.started,
	})
	if err := os.WriteFile(engineFile("engine.json"), meta, 0o600); err != nil {
		return "", err
	}

	mux := http.NewServeMux()
	auth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, req *http.Request) {
			got := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(tok)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			next(w, req)
		}
	}
	mux.HandleFunc("GET /status", auth(h.engineStatus))
	mux.HandleFunc("GET /sessions", auth(h.engineSessions))
	mux.HandleFunc("POST /session/start", auth(h.engineStart))
	mux.HandleFunc("POST /session/stop", auth(h.engineStop))
	mux.HandleFunc("POST /shutdown", auth(h.engineShutdown))

	ln, err := listenControl(endpoint)
	if err != nil {
		return "", err
	}
	go func() { _ = (&http.Server{Handler: mux}).Serve(ln) }()
	return endpoint, nil
}

func writeJSONBytes(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

// keyID is a short one-way fingerprint of the account key. The app compares it
// with its own key's fingerprint to tell which account this engine is
// registered under, without the key itself ever being reported.
func keyID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

// engineStatus: what the app needs to show the machine's state.
func (h *host) engineStatus(w http.ResponseWriter, _ *http.Request) {
	var machine struct {
		Code string `json:"code"`
	}
	if data, err := os.ReadFile(sessionFile()); err == nil {
		_ = json.Unmarshal(data, &machine)
	}
	writeJSONBytes(w, http.StatusOK, map[string]any{
		"version": version, "pid": os.Getpid(), "relay": h.relay,
		"machine_code": machine.Code, "online": h.connected.Load(), "key_id": keyID(h.key),
		"started": h.eng.started, "running": h.eng.running(),
	})
}

type engineSession struct {
	Name     string    `json:"name"`
	Code     string    `json:"code,omitempty"`
	Dir      string    `json:"dir,omitempty"`
	Relay    string    `json:"relay,omitempty"`
	Modified time.Time `json:"modified"`
	Pid      int       `json:"pid,omitempty"`
	Running  bool      `json:"running,omitempty"`
}

// engineSessions lists the sessions saved on this machine (the app combines
// this with the relay's view for online status).
func (h *host) engineSessions(w http.ResponseWriter, _ *http.Request) {
	files, _ := filepath.Glob(filepath.Join(sessionDir(), "*.json"))
	out := []engineSession{}
	for _, f := range files {
		n := strings.TrimSuffix(filepath.Base(f), ".json")
		if strings.HasPrefix(n, "_") { // the engine's own machine registration
			continue
		}
		var ss savedSession
		if data, err := os.ReadFile(f); err != nil || json.Unmarshal(data, &ss) != nil {
			continue
		}
		v := engineSession{Name: n, Code: ss.Code, Dir: ss.Dir, Relay: ss.Relay}
		if st, err := os.Stat(f); err == nil {
			v.Modified = st.ModTime()
		}
		if pid, ok := h.eng.alive(n); ok {
			v.Pid, v.Running = pid, true
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Modified.After(out[j].Modified) })
	writeJSONBytes(w, http.StatusOK, map[string]any{"sessions": out})
}

// engineStart: body {dir, name, group, mode} — same semantics as the web
// console's machine/start.
func (h *host) engineStart(w http.ResponseWriter, req *http.Request) {
	var body struct{ Dir, Name, Group, Mode string }
	if json.NewDecoder(req.Body).Decode(&body) != nil || body.Dir == "" {
		http.Error(w, "dir is required", http.StatusBadRequest)
		return
	}
	out, code := h.startSession([]string{body.Dir, body.Name, body.Group, body.Mode})
	w.Header().Set("Content-Type", "application/json")
	if code != 0 {
		w.WriteHeader(http.StatusUnprocessableEntity)
	} else {
		w.WriteHeader(http.StatusOK)
	}
	_, _ = w.Write([]byte(out))
}

// engineStop: body {name} — stop a headless session this engine started.
func (h *host) engineStop(w http.ResponseWriter, req *http.Request) {
	var body struct{ Name string }
	if json.NewDecoder(req.Body).Decode(&body) != nil || body.Name == "" {
		http.Error(w, "name is required", http.StatusBadRequest)
		return
	}
	if !h.eng.stop(filepath.Base(body.Name)) {
		http.Error(w, "this engine did not start session "+body.Name, http.StatusNotFound)
		return
	}
	writeJSONBytes(w, http.StatusOK, map[string]string{"stopped": body.Name})
}

// engineShutdown: body {force} — stop every session this engine started, then
// exit. With live sessions and force=false the app gets the count to confirm.
func (h *host) engineShutdown(w http.ResponseWriter, req *http.Request) {
	var body struct{ Force bool }
	_ = json.NewDecoder(req.Body).Decode(&body)
	if n := h.eng.running(); n > 0 && !body.Force {
		writeJSONBytes(w, http.StatusConflict, map[string]int{"running": n})
		return
	}
	h.eng.stopAll()
	cleanupControl(controlEndpoint())
	_ = os.Remove(engineFile("engine.json"))
	writeJSONBytes(w, http.StatusOK, map[string]bool{"stopping": true})
	go func() {
		time.Sleep(200 * time.Millisecond) // let the response reach the app
		os.Exit(0)
	}()
}
