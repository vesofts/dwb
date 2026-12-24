// dwb-host runs on the user's machine. It registers with the relay, prints a
// pairing code, then long-polls the relay for requests from the agent and
// executes them locally as the current user: file read/write/edit, bash,
// background jobs, image pulls, and chat (say / wait / bye) on this terminal.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vesofts/dwb/internal/joinprompt"
	"github.com/vesofts/dwb/internal/proto"
)

const (
	waitTimeout    = 240 * time.Second
	defaultBashSec = 300
	maxBashSec     = 540
	maxReadLines   = 2000
)

type bgJob struct {
	pid     int
	logPath string
	done    chan struct{}
	exit    int
}

type host struct {
	relay  string
	token  string
	code   string       // relay session code, for the local history
	hist   *historySync // local transcript copy (nil in daemon/app mode)
	dir    string
	http   *http.Client
	input  chan string // lines typed by the user
	bgMu   sync.Mutex
	bgJobs map[int]*bgJob
	bgDone []string
	bgSig  chan struct{}

	readMu sync.Mutex
	reads  map[string]string // read spec -> file stamp at last read, to skip unchanged rereads

	ui                    *ui
	ending                atomic.Bool // endSession in progress; the poll loop must not report the close
	key                   string      // web console account key; empty registers an anonymous session
	newKey                bool        // key came from -key: save it once the relay accepts it
	ctl                   control
	daemon                bool         // machine agent: serves ls / start instead of agent ops
	eng                   *engineState // desktop app engine: sessions started via the control API
	shareContext          bool
	offlineTimeoutSeconds *int64 // passed only when creating a new session

	updateMu      sync.Mutex
	updateTarget  atomic.Pointer[string]
	failedVersion string // guarded by updateMu
	retryAfter    time.Time
	connected     atomic.Bool // last relay poll succeeded (engine status)

	// waitMu guards relayBoot, the relay process seen by the last poll
	// (proto.HeaderRelayBoot, "" for older relays), and waits, the open dwb
	// waits by request id. A restarted relay forgets the waits it handed out,
	// so they are cancelled: else they would compete with the agent's new wait
	// for the user's next message and send it to a relay that drops it.
	waitMu    sync.Mutex
	relayBoot string
	waits     map[string]*openWait

	// front holds user messages of replies the relay did not take (requeue),
	// older than anything in input: waits and drainInput take them first. Every
	// message gets a sequence number when first taken from input; front stays
	// sorted by it, so requeues finishing in any order restore typing order.
	// frontSig is closed (and replaced) on every addition: wakes all waiters.
	inMu     sync.Mutex
	front    []queuedMsg
	frontSig chan struct{}
	inSeq    uint64
	takenSeq map[*proto.Response][]uint64 // seqs of the messages a reply carries, until sent
	takenIDs map[*proto.Response][]string // their console MsgIDs ("" for terminal input), same order

	// opMu guards activeOps (agent ops running, waits excluded) and stopping
	// (an update was accepted: no new agent op starts). session_update.go
	opMu      sync.Mutex
	activeOps int
	stopping  bool
	exitFn    func(int) // tests; nil: os.Exit

	// daemon: session processes it started, by name, and per-name locks so
	// concurrent wakes and restarts start one process (session_update.go).
	restartMu    sync.Mutex
	children     map[string]spawned
	nameLocks    map[string]chan struct{}
	restartPoll  time.Duration
	restartWait  time.Duration
	spawnFn      func(dir, name, updateID string) (int, error) // tests
	runStateFn   func(name string) runState                    // tests
	runLock      *os.File                                      // held for the process's life (session_update.go)
	takeBusy     map[*proto.Response]bool                      // waits holding a taken message until sent (h.inMu)
	pollUpdateID string                                        // update id for the first ready poll (loop goroutine only)
	probeFn      func(string) (string, error)                  // tests
	installFn    func(version string) error                    // tests

	inbox    *inbox            // durable store of console messages (inbox.go); nil in daemon/app mode
	inputSeq map[string]uint64 // request id -> queue position reserved in poll order (h.inMu)
}

type queuedMsg struct {
	seq  uint64
	text string
	id   string // console MsgID, "" for terminal input
}

type openWait struct {
	boot   string        // relay process that handed it out
	cancel chan struct{} // closed when that relay is known to be gone
}

// Explicit -mode always wins, independent of legacy flag order.
func permissionFlags(fs *flag.FlagSet) func() string {
	mode := fs.String("mode", defaultMode, "initial remote permissions (also the maximum when given explicitly): plan (read only, plan first), ask (approve every write and command), edits (free edits in this directory), full (no prompts); /mode in the session")
	auto := fs.Bool("auto", false, "deprecated: use -mode edits")
	full := fs.Bool("full", false, "deprecated: use -mode full")
	return func() string {
		explicit := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "mode" {
				explicit = true
			}
		})
		if explicit {
			return *mode
		}
		return legacyMode(*auto, *full)
	}
}

// permissionMaximum is the highest mode the web console may switch to. An
// explicit -max-mode wins; otherwise an explicit -mode, -auto or -full also
// limits it (as before); otherwise it is defaultMaximum. The start mode must
// not be above it.
func permissionMaximum(fs *flag.FlagSet, mode, maxFlag string) (string, error) {
	maximum := defaultMaximum
	if maxFlag != "" {
		maximum = maxFlag
	} else {
		fs.Visit(func(f *flag.Flag) {
			switch f.Name {
			case "mode", "auto", "full":
				maximum = mode
			}
		})
	}
	if modeRank[maximum] == 0 {
		return "", fmt.Errorf("invalid -max-mode: expected plan, ask, edits or full")
	}
	if !allowedMode(mode, maximum) {
		return "", fmt.Errorf("-mode %s is above the maximum %s", mode, maximum)
	}
	return maximum, nil
}

func main() {
	if handled, code := maybeRunSubcommand(os.Args[1:]); handled {
		os.Exit(code)
	}
	relay := flag.String("relay", defaultRelay, "relay base URL")
	dir := flag.String("dir", "", "working directory (default: the current directory)")
	fresh := flag.Bool("new", false, "start a new session; without -name it gets the next free name <folder>-2, -3, …")
	name := flag.String("name", "", "session name (default <folder>-default); each name is a separate, resumable session")
	list := flag.Bool("list", false, "list this folder's saved sessions and exit (-list -all: every folder)")
	all := flag.Bool("all", false, "with -list: sessions of every folder")
	key := flag.String("key", "", "account key from the web console; saved, so sessions you start appear under your account (env DWB_KEY)")
	share := flag.Bool("share-context", false, "share local agent instructions, skill names and handoff metadata with the agent")
	permissionMode := permissionFlags(flag.CommandLine)
	maxMode := flag.String("max-mode", "", "highest permission the web console may switch to (default full; with an explicit -mode it is that mode)")
	offlineTimeout := flag.Int64("offline-timeout-seconds", -1, "agent offline timeout for a new session; 0 disables it")
	flag.StringVar(&sessionGroup, "group", "", "session group shown in the web console")
	headless := flag.Bool("headless", false, "no terminal input: the session is driven from the web console")
	daemon := flag.Bool("daemon", false, "run as the machine's agent for the web console: browse directories and start sessions from the web (needs -key)")
	app := flag.Bool("app", false, "run as the DWB desktop app's engine: the machine daemon plus a local control API (needs -key)")
	debug := flag.Bool("debug", false, "write a trace of relay calls and requests to ~/.dwb-host/logs/debug-<session>.log (env DWB_DEBUG=1)")
	check := flag.Bool("check", false, "test the connection to the relay and the account key, then exit")
	showVersion := flag.Bool("version", false, "print the version and exit")
	noUpdate := flag.Bool("no-update", false, "disable automatic host updates")
	langFlag := flag.String("lang", "", "language: en, zh, zh-TW, de, ja (default: from the locale)")
	flag.Parse()
	mode := permissionMode()
	if modeNames[mode] == "" {
		fmt.Fprintln(os.Stderr, "invalid -mode: expected plan, ask, edits or full")
		os.Exit(2)
	}
	maximum, err := permissionMaximum(flag.CommandLine, mode, *maxMode)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	lang = detectLang(*langFlag)
	if *showVersion {
		fmt.Println("dwb-host", version)
		return
	}
	setupProxy()
	if *name == "" && flag.NArg() > 0 { // dwb-host <name> == dwb-host -name <name>
		*name = flag.Arg(0)
	}
	if *dir == "" {
		*dir, _ = os.Getwd()
	}
	*dir, _ = filepath.Abs(*dir)
	if err := secureHostState(); err != nil {
		fmt.Fprintln(os.Stderr, "cannot secure host state:", err)
		os.Exit(1)
	}
	folder := filepath.Base(*dir)
	switch {
	case *name != "":
		sessionName = resolveName(folder, *name)
	case *fresh:
		sessionName = nextFreeName(folder)
	default:
		sessionName = folder + "-default"
	}
	// older builds kept a single ~/.dwb-host/session.json: adopt it once
	if old := filepath.Join(filepath.Dir(sessionDir()), "session.json"); *name == "" && !*fresh {
		if _, err := os.Stat(sessionFile()); os.IsNotExist(err) {
			_ = os.MkdirAll(sessionDir(), 0o700)
			_ = os.Rename(old, sessionFile())
		}
	}
	if *list {
		listSessions(folder, *dir, *all)
		return
	}
	if *noUpdate {
		os.Setenv("DWB_NO_UPDATE", "1")
	}
	if *app { // updates ship with the app bundle
		os.Setenv("DWB_NO_UPDATE", "1")
	}
	if *check {
		os.Exit(runCheck(strings.TrimRight(*relay, "/"), loadKey(*key)))
	}
	takeRestartMarker() // clear markers left by older binaries
	h := &host{
		relay:  strings.TrimRight(*relay, "/"),
		dir:    *dir,
		http:   &http.Client{Timeout: 60 * time.Second},
		input:  make(chan string, 64),
		bgJobs: map[int]*bgJob{},
		bgSig:  make(chan struct{}, 1),
		reads:  map[string]string{},
		key:    loadKey(*key),
		newKey: *key != "",
	}
	os.Unsetenv("DWB_KEY") // do not pass the account key to agent commands
	if *offlineTimeout >= 0 {
		h.offlineTimeoutSeconds = offlineTimeout
	}
	h.ui = newUI(h.input, h.detach, h.endSession)
	if *debug || os.Getenv("DWB_DEBUG") != "" {
		if p := startDebug(); p != "" {
			fmt.Println("debug log:", p)
		}
	}
	h.ctl.mode, h.ctl.maximum = mode, maximum
	h.shareContext = *share
	h.ui.onSubmit = h.onSubmit
	h.ui.headless = *headless
	if *daemon {
		h.runDaemon()
		return
	}
	if *app {
		h.runApp()
		return
	}
	if !h.claimSession(*name != "" && *fresh) {
		h.ui.restore()
		fmt.Printf("[dwb-host] session %s is already running in another dwb-host process on this computer (or its lock file cannot be used: %s)\n", sessionName, runLockPath(sessionName))
		os.Exit(1)
	}
	h.connect(*fresh)

	h.pollUpdateID = os.Getenv(updateIDEnv) // reported by the first ready poll
	os.Unsetenv(updateIDEnv)                // not for its commands or a later restart
	h.persistMode()
	if h.code != "" { // durable console messages a previous process stored
		h.inbox = openInbox(inboxPath(h.relay, h.code))
		h.restoreInbox()
	}
	if h.code != "" { // before the UI and the poll loop can reach h.hist
		h.hist = newHistorySync(h.relay, h.code, h.token, &http.Client{Timeout: 60 * time.Second})
		h.hist.warn = func(m string) { h.ui.print(cYellow + "⏺ " + cReset + m) }
		if h.key != "" {
			h.hist.secrets = []string{h.key}
		}
	}
	h.ui.start()
	if h.hist != nil {
		h.hist.start()
	}
	go h.publishSettings()
	go func() {
		c := make(chan os.Signal, 1)
		signal.Notify(c, termSignals()...)
		<-c
		h.detach()
	}()
	h.loop()
}

// savedSession lets a restarted dwb-host resume the same relay session, so
// the agent keeps its context without a new pairing code.
type savedSession struct {
	Relay     string `json:"relay"`
	Code      string `json:"code"`
	HostToken string `json:"host_token"`
	Dir       string `json:"dir,omitempty"` // working directory, for -list
	// Mode: the permission mode last in effect, restored when the daemon
	// restarts the session (wake, update) without one. Older files: "".
	Mode string `json:"mode,omitempty"`
}

var defaultRelay = "https://getdwb.com"

var (
	sessionName  = "default"
	sessionGroup string
)

// resolveName lets a session be named without its folder prefix: in folder
// "proj", "2" means "proj-2". A saved full name (or an old unprefixed one)
// is used as is.
func resolveName(folder, name string) string {
	saved := func(n string) bool {
		_, err := os.Stat(filepath.Join(sessionDir(), filepath.Base(n)+".json"))
		return err == nil
	}
	prefixed := folder + "-" + name
	if saved(prefixed) {
		return prefixed
	}
	if saved(name) || strings.HasPrefix(name, folder+"-") {
		return name
	}
	return prefixed
}

func keyFile() string { return filepath.Join(filepath.Dir(sessionDir()), "key") }

// loadKey returns the account key from -key, DWB_KEY, or the saved file.
func loadKey(flagKey string) string {
	if flagKey != "" {
		return flagKey
	}
	if k := os.Getenv("DWB_KEY"); k != "" {
		return k
	}
	data, _ := os.ReadFile(keyFile())
	return strings.TrimSpace(string(data))
}

// nextFreeName returns <folder>-2, <folder>-3, … whichever is not saved yet.
func nextFreeName(folder string) string {
	for i := 2; ; i++ {
		n := fmt.Sprintf("%s-%d", folder, i)
		if _, err := os.Stat(filepath.Join(sessionDir(), n+".json")); os.IsNotExist(err) {
			return n
		}
	}
}

func sessionDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dwb-host", "sessions")
}

func sessionFile() string {
	return filepath.Join(sessionDir(), filepath.Base(sessionName)+".json")
}

func listSessions(folder, dir string, all bool) {
	files, _ := filepath.Glob(filepath.Join(sessionDir(), "*.json"))
	if len(files) == 0 {
		fmt.Println(L("no saved sessions"))
		return
	}
	shown, hidden := 0, 0
	for _, f := range files {
		if strings.HasPrefix(filepath.Base(f), "_") { // the daemon's own registration
			continue
		}
		var ss savedSession
		data, _ := os.ReadFile(f)
		_ = json.Unmarshal(data, &ss)
		st, _ := os.Stat(f)
		n := strings.TrimSuffix(filepath.Base(f), ".json")
		here := ss.Dir == dir || (ss.Dir == "" && strings.HasPrefix(n, folder+"-"))
		if !all && !here {
			hidden++
			continue
		}
		shown++
		if short, ok := strings.CutPrefix(n, folder+"-"); ok {
			n = short + "  (" + n + ")"
		}
		fmt.Printf("%-28s code %s  %s  saved %s\n", n, ss.Code, ss.Relay, st.ModTime().Format("01-02 15:04"))
	}
	if shown == 0 {
		fmt.Println(L("no saved sessions in this folder"))
	}
	if hidden > 0 {
		fmt.Printf(L("(%d session(s) of other folders: dwb-host -list -all)\n"), hidden)
	}
	fmt.Println("resume one with: dwb-host <name>  (in this folder the prefix " + folder + "- can be left out; plain dwb-host resumes " + folder + "-default)")
}

func (h *host) connect(fresh bool) {
	if !fresh && h.resume() {
		return
	}
	h.register()
}

func (h *host) resume() bool {
	data, err := os.ReadFile(sessionFile())
	if err != nil {
		return false
	}
	var ss savedSession
	if json.Unmarshal(data, &ss) != nil || ss.Relay != h.relay || ss.HostToken == "" {
		return false
	}
	req, _ := http.NewRequest("POST", h.relay+"/v1/host/resume", nil)
	req.Header.Set("X-DWB-Version", version)
	if h.daemon {
		req.Header.Set(proto.HeaderOfflineTimeout, "1")
	}
	req.Header.Set("Authorization", "Bearer "+ss.HostToken)
	if err := signDevice(req, nil); err != nil {
		// without its device key the relay would refuse a device-bound session: keep the file
		h.ui.restore()
		fmt.Printf(L("[dwb-host] cannot read this computer's dwb identity (%v); session %s is kept. Fix ~/.dwb-host permissions, or start a new session with dwb-host -new\n"), err, ss.Code)
		os.Exit(1)
	}
	if h.key != "" { // claims a session started without a key for this account
		req.Header.Set("X-DWB-Key", h.key)
	}
	resp, err := h.http.Do(req)
	if err != nil {
		h.ui.print(cYellow + "⏺ " + cReset + L("Could not reach the relay to resume: ") + err.Error())
		return false
	}
	defer resp.Body.Close()
	if resumeAction(resp.StatusCode) == resumeKeep {
		// refused for now (computer held by another account, plan limit, device
		// proof, newer dwb-host needed, relay trouble): keep the saved session
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		h.ui.restore()
		fmt.Printf(L("[dwb-host] the relay refused to resume session %s: %s\n"), ss.Code, strings.TrimSpace(string(msg)))
		fmt.Println(L("[dwb-host] the session is kept; run dwb-host again once this is resolved (dwb-host -new starts a separate one)."))
		os.Exit(1)
	}
	var rr struct {
		Joined      bool   `json:"joined"`
		AgentOnline *bool  `json:"agent_online"`
		Owner       string `json:"owner"`
		Web         string `json:"web"`
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(resp.Body).Decode(&rr) != nil {
		h.ui.print(cDim + fmt.Sprintf(L("Saved session %s has expired; starting a new one."), ss.Code) + cReset)
		_ = os.Remove(sessionFile())
		return false
	}
	h.token, h.code = ss.HostToken, ss.Code
	h.connected.Store(true)
	if h.daemon {
		return true
	}
	defer h.announce(rr.Owner, rr.Web, true)
	if rr.Joined {
		defer h.ui.markJoined()
	}
	msg := L("the agent can continue where it left off, no new pairing code needed")
	if rr.Joined && rr.AgentOnline != nil && !*rr.AgentOnline {
		msg = L("the cloud agent is not connected right now. On the agent side send: ") + cBold + joinprompt.Continue(lang, ss.Code) + cReset + cOrange + L(" (or start a new session: dwb-host -new)")
	}
	if !rr.Joined {
		msg = L("not joined yet; send this to the agent:") + "\n" + cOrange + "│" + cReset + "   " + cBlue + joinMessage(h.relay, ss.Code) + cReset
	}
	h.ui.print(fmt.Sprintf("%s╭─ %s✻ dwb-host%s%s ─ %s %s%s\n%s│%s %s\n%s│%s %s%s%s\n%s╰──────────────────────────────────────────%s",
		cOrange, cBold, cReset, cOrange, L("resumed session"), sessionName+" ("+ss.Code+")", cReset, cOrange, cReset, msg, cOrange, cReset, cDim, L("new session: dwb-host -new · end this one: /end"), cReset, cOrange, cReset))
	return true
}

func (h *host) register() {
	u, _ := user.Current()
	hn, _ := os.Hostname()
	info := fmt.Sprintf("%s@%s (%s/%s), dir %s", u.Username, hn, runtime.GOOS, runtime.GOARCH, h.dir)
	kind := "session"
	if h.daemon {
		kind = "machine"
	}
	data := map[string]any{"host_info": info, "name": sessionName, "group": sessionGroup, "kind": kind}
	if h.offlineTimeoutSeconds != nil && !h.daemon {
		data["offline_timeout_seconds"] = *h.offlineTimeoutSeconds
	}
	body, _ := json.Marshal(data)
	req, _ := http.NewRequest("POST", h.relay+"/v1/host/register", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-DWB-Version", version)
	if h.daemon {
		req.Header.Set(proto.HeaderOfflineTimeout, "1")
	}
	if err := signDevice(req, body); err != nil {
		dbg("device identity: %v (registering like an older dwb-host)", err)
	}
	if h.key != "" {
		req.Header.Set("X-DWB-Key", h.key)
	}
	resp, err := h.http.Do(req)
	if err != nil {
		log.Fatalf("register: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		h.ui.restore()
		fmt.Printf(L("[dwb-host] the relay refused a new session: %s\n"), strings.TrimSpace(string(msg)))
		os.Exit(1)
	}
	var rr proto.RegisterResp
	if err := json.NewDecoder(resp.Body).Decode(&rr); err != nil {
		log.Fatalf("register: %v", err)
	}
	if h.newKey {
		_ = os.MkdirAll(filepath.Dir(keyFile()), 0o700)
		_ = os.WriteFile(keyFile(), []byte(h.key+"\n"), 0o600)
	}
	h.token, h.code = rr.HostToken, rr.Code
	h.connected.Store(true)
	defer h.announce(rr.Owner, rr.Web, false)
	if data, err := json.Marshal(savedSession{Relay: h.relay, Code: rr.Code, HostToken: rr.HostToken, Dir: h.dir}); err == nil {
		_ = os.MkdirAll(sessionDir(), 0o700)
		_ = os.WriteFile(sessionFile(), data, 0o600)
	}
	if h.daemon {
		return // a machine is not joined by an agent: no pairing code to show
	}
	join := joinMessage(h.relay, rr.Code)
	h.ui.print(fmt.Sprintf("%s╭─ %s✻ dwb-host%s%s ─ "+L("new session")+" "+sessionName+" ─────────────%s\n"+
		"%s│%s %s\n"+
		"%s│%s\n"+
		"%s│%s "+L("Send this to the agent:")+"\n"+
		"%s│%s   %s%s%s\n"+
		"%s│%s "+L("Or with dwb installed:")+" %s%s%s\n"+
		"%s╰────────────────────────────────────────────────%s\n",
		cOrange, cBold, cReset, cOrange, cReset,
		cOrange, cReset, info+"\n"+cOrange+"│"+cReset+" "+cDim+"dwb-host "+version+" → "+h.relay+cReset,
		cOrange, cReset,
		cOrange, cReset,
		cOrange, cReset, cBlue, join, cReset,
		cOrange, cReset, cDim, joinprompt.Command(h.relay, rr.Code), cReset,
		cOrange, cReset))
}

// detach leaves the session on the relay so a restarted dwb-host resumes it.
func (h *host) detach() {
	h.ui.restore()
	h.finalHistory()
	fmt.Println(L("\n[dwb-host] detached. The session is kept; run dwb-host again to resume it (-new for a new one)."))
	os.Exit(0)
}

// finalHistory saves the transcript tail before exit, bounded so a slow
// relay cannot hold the exit, and says so when it could not.
func (h *host) finalHistory() {
	if h.hist == nil {
		return
	}
	if err := h.hist.final(historyFinalWait); err != nil {
		fmt.Printf("[dwb-host] local history may miss the latest events (%v); kept so far: %s\n", err, h.hist.handoff())
	}
}

// endSession closes the session for good (agent bye, or /end typed here).
func (h *host) endSession() {
	h.ending.Store(true)
	h.ui.restore()
	h.finalHistory() // before close: the token stops working after it
	req, _ := http.NewRequest("POST", h.relay+"/v1/host/close", nil)
	req.Header.Set("Authorization", "Bearer "+h.token)
	_ = signDevice(req, nil)
	if resp, err := h.http.Do(req); err == nil {
		resp.Body.Close()
	}
	_ = os.Remove(sessionFile())
	fmt.Println(L("\n[dwb-host] session ended"))
	os.Exit(0)
}

func (h *host) loop() {
	if h.updatesEnabled() {
		go h.watchRelease()
	}
	poll := &http.Client{Timeout: 40 * time.Second}
	backoff := time.Duration(0)
	for {
		req, _ := http.NewRequest("GET", h.relay+"/v1/host/next", nil)
		_ = signDevice(req, nil) // required for device-bound sessions; a failure shows as 403 and is retried
		req.Header.Set("Authorization", "Bearer "+h.token)
		if h.daemon {
			req.Header.Set(proto.HeaderOfflineTimeout, "1")
		}
		h.advertiseUpdate(req)
		if h.pollUpdateID != "" { // restarted for an update: ready now, say which
			req.Header.Set(proto.HeaderUpdateID, h.pollUpdateID)
		}
		resp, err := poll.Do(req)
		if err != nil {
			h.connected.Store(false)
			dbg("poll error: %v", err)
			// keep retrying forever: the session waits on the relay meanwhile
			if backoff == 0 {
				h.ui.print(cYellow + "⏺ " + cReset + L("Relay unreachable, reconnecting… (") + err.Error() + ")")
				backoff = time.Second
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, 30*time.Second)
			continue
		}
		if backoff != 0 && (resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNoContent) {
			h.ui.print(cGreen + "⏺ " + cReset + L("Reconnected"))
			backoff = 0
		}
		if resp.StatusCode != http.StatusNoContent {
			dbg("poll -> %s", resp.Status)
		}
		switch resp.StatusCode {
		case http.StatusOK:
			h.connected.Store(true)
			h.pollUpdateID = ""
			boot := h.noteRelayBoot(resp.Header.Get(proto.HeaderRelayBoot))
			var pr proto.Request
			err := json.NewDecoder(resp.Body).Decode(&pr)
			resp.Body.Close()
			if err == nil {
				h.reserveInputSeq(&pr) // in poll order, before handlers race
				go h.handle(&pr, boot)
			}
		case http.StatusNoContent:
			h.connected.Store(true)
			h.pollUpdateID = ""
			h.noteRelayBoot(resp.Header.Get(proto.HeaderRelayBoot))
			resp.Body.Close()
		case http.StatusUnauthorized, http.StatusGone:
			resp.Body.Close()
			if h.ending.Load() {
				select {} // endSession exits the process
			}
			h.ui.restore()
			_ = os.Remove(sessionFile())
			if h.hist != nil { // the token is dead: nothing more can be fetched
				h.hist.stop(time.Second)
				h.hist.release()
				fmt.Printf("[dwb-host] local history may miss the last events of this session; kept: %s\n", h.hist.handoff())
			}
			if resp.StatusCode == http.StatusGone {
				fmt.Println(L("[dwb-host] the session was ended (in the web console, by the agent, or by plan limits). Run dwb-host again for a new one."))
			} else {
				fmt.Printf("[dwb-host] the relay no longer has this session (%s). Run dwb-host again for a new pairing code.\n", resp.Status)
			}
			os.Exit(1)
		case http.StatusConflict:
			// another account took this computer while we were away: wait until it is free
			h.connected.Store(false)
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			resp.Body.Close()
			if backoff == 0 {
				h.ui.print(cYellow + "⏺ " + cReset + strings.TrimSpace(string(msg)) + L(" (retrying)"))
				backoff = time.Second
			}
			time.Sleep(30 * time.Second)
		default:
			// 502/503/504 etc.: the relay is restarting or a proxy hiccuped; the
			// session is still there, so keep reconnecting like a network error
			h.connected.Store(false)
			resp.Body.Close()
			if backoff == 0 {
				h.ui.print(cYellow + "⏺ " + cReset + L("Relay returned ") + resp.Status + L(", reconnecting…"))
				backoff = time.Second
			}
			time.Sleep(backoff)
			backoff = min(backoff*2, 30*time.Second)
		}
	}
}

// noteRelayBoot records the relay process behind a 200/204 poll answer and
// cancels the waits another relay process handed out. Only the relay itself
// answers 200/204 (proxy errors are 5xx), and a relay that sends the header
// always does, so any change, to or from "", is a different process. An
// unchanged id, as after a mere network outage, keeps the waits; between two
// older relays ("" to "") a restart cannot be seen and nothing is cancelled.
func (h *host) noteRelayBoot(boot string) string {
	h.waitMu.Lock()
	defer h.waitMu.Unlock()
	if boot == h.relayBoot {
		return boot
	}
	dbg("relay boot %q -> %q", h.relayBoot, boot)
	h.relayBoot = boot
	for id, w := range h.waits {
		if w.boot != boot {
			dbg("wait %s cancelled: the relay that sent it restarted", id)
			close(w.cancel)
			delete(h.waits, id)
		}
	}
	return boot
}

// openWaitFor registers a wait handed out by relay process boot; its cancel
// channel is already closed when that relay was replaced before the wait's
// goroutine got here.
func (h *host) openWaitFor(id, boot string) (<-chan struct{}, func()) {
	h.waitMu.Lock()
	defer h.waitMu.Unlock()
	w := &openWait{boot: boot, cancel: make(chan struct{})}
	if boot != h.relayBoot {
		close(w.cancel)
		return w.cancel, func() {}
	}
	if h.waits == nil {
		h.waits = map[string]*openWait{}
	}
	h.waits[id] = w
	return w.cancel, func() {
		h.waitMu.Lock()
		if h.waits[id] == w {
			delete(h.waits, id)
		}
		h.waitMu.Unlock()
	}
}

// waiting: some dwb wait is open.
func (h *host) waiting() bool {
	h.waitMu.Lock()
	defer h.waitMu.Unlock()
	return len(h.waits) > 0
}

// replyRetry bounds how long send keeps retrying a reply the network lost.
var replyRetry = 2 * time.Minute

// send delivers a reply. Network errors and gateway errors are retried for a
// while, so a result already produced (a message a wait took, a command's
// output) is not lost to a blip; the relay answers a repeat with ReplyDup.
// taken are user messages the reply carries besides resp.Steer (the one a
// wait took). When the relay says nobody waits for the reply any more
// (restarted, or the agent's call expired) or it cannot be delivered at all,
// those messages go back to the input for the agent's next wait: at least
// once, since losing a message is worse than the rare double where the agent
// did get it. The user is told the message is kept, not that the agent has it.
func (h *host) send(resp *proto.Response, taken ...string) (confirmed bool) {
	defer func() {
		h.inMu.Lock()
		delete(h.takenSeq, resp)
		delete(h.takenIDs, resp)
		h.releaseTakeBusyLocked(resp)
		h.inMu.Unlock()
	}()
	var carried []string // console messages this reply hands to the agent
	if resp.Inbox == "" {
		h.inMu.Lock()
		for _, id := range h.takenIDs[resp] {
			if id != "" {
				carried = append(carried, id)
			}
		}
		h.inMu.Unlock()
		resp.MsgIDs = append(resp.MsgIDs, carried...)
	}
	if h.hist != nil {
		defer h.hist.poke() // the call and its result are in the transcript now
	}
	body, _ := json.Marshal(resp)
	retry := !resp.Closed // bye: the session is ending, do not hold the exit
	deadline := time.Now().Add(replyRetry)
	backoff := time.Second
	for {
		req, _ := http.NewRequest("POST", h.relay+"/v1/host/reply", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+h.token)
		_ = signDevice(req, body)
		req.Header.Set("Content-Type", "application/json")
		r, err := h.http.Do(req)
		if err == nil {
			r.Body.Close()
			switch {
			case r.StatusCode < 300:
				if r.Header.Get(proto.HeaderReply) == proto.ReplyUnknown {
					dbg("reply %s: the relay no longer waits for it", resp.ID)
					h.requeue(resp, taken, L("The relay restarted or the agent's call expired before your message reached it; it is kept for the agent's next dwb wait"))
				} else if h.inbox != nil {
					h.inbox.consume(carried) // the relay holds them for the agent now
				}
				st := r.Header.Get(proto.HeaderReply)
				return st == proto.ReplyOK || st == proto.ReplyDup // dup: an earlier attempt was taken
			case r.StatusCode == http.StatusUnauthorized || r.StatusCode == http.StatusGone || r.StatusCode == http.StatusForbidden:
				// refused (session gone, device proof failed): retrying will not help,
				// but a message it carried must stay here rather than vanish
				log.Printf("reply: %s", r.Status)
				h.requeue(resp, taken, L("A reply was refused by the relay, so the agent did not get your message; it is kept for the agent's next dwb wait"))
				return
			}
			err = fmt.Errorf("%s", r.Status)
		}
		log.Printf("reply: %v", err)
		if !retry || h.ending.Load() || time.Now().Add(backoff).After(deadline) {
			h.requeue(resp, taken, L("A reply could not reach the relay, so the agent may or may not have your message; it is kept for the agent's next dwb wait"))
			return
		}
		time.Sleep(backoff)
		backoff = min(backoff*2, 15*time.Second)
	}
}

// requeue keeps the user messages and finished-job notes of an undelivered
// reply. Messages go to the front queue, ahead of anything typed since, with
// no size limit, so none is dropped or reordered. Logs counts, never content.
func (h *host) requeue(resp *proto.Response, taken []string, note string) {
	var msgs []string
	for _, m := range append(append([]string{}, taken...), resp.Steer...) {
		if strings.TrimSpace(m) != "" {
			msgs = append(msgs, m)
		}
	}
	if len(msgs) > 0 {
		h.inMu.Lock()
		seqs, ids := h.takenSeq[resp], h.takenIDs[resp]
		for i, m := range msgs {
			var seq uint64
			id := ""
			if len(seqs) == len(msgs) {
				seq = seqs[i]
				if len(ids) == len(msgs) {
					id = ids[i]
				}
			} else { // not taken through nextInput/drainInputFor: order unknown, keep it after the known ones
				h.inSeq++
				seq = h.inSeq
			}
			h.pushFrontLocked(queuedMsg{seq: seq, text: m, id: id})
		}
		h.inMu.Unlock()
	}
	if len(resp.BGDone) > 0 {
		h.bgMu.Lock()
		h.bgDone = append(append([]string{}, resp.BGDone...), h.bgDone...)
		h.bgMu.Unlock()
		select {
		case h.bgSig <- struct{}{}:
		default:
		}
	}
	dbg("reply %s undelivered: %d message(s), %d job note(s) kept", resp.ID, len(msgs), len(resp.BGDone))
	if len(msgs) > 0 && h.ui != nil {
		h.ui.print(cYellow + "⏺ " + cReset + note)
	}
}

// frontSigLocked: closed when the front queue next gets messages. h.inMu held.
func (h *host) frontSigLocked() chan struct{} {
	if h.frontSig == nil {
		h.frontSig = make(chan struct{})
	}
	return h.frontSig
}

// pushFrontLocked inserts m by sequence number and wakes every waiter. h.inMu held.
func (h *host) pushFrontLocked(m queuedMsg) {
	i := len(h.front)
	for i > 0 && h.front[i-1].seq > m.seq {
		i--
	}
	h.front = append(h.front, queuedMsg{})
	copy(h.front[i+1:], h.front[i:])
	h.front[i] = m
	close(h.frontSigLocked())
	h.frontSig = nil
}

// noteTakenLocked records that resp carries the message with seq (and
// console id, "" for terminal input). h.inMu held.
func (h *host) noteTakenLocked(resp *proto.Response, seq uint64, id string) {
	if resp == nil {
		return
	}
	if h.takenSeq == nil {
		h.takenSeq = map[*proto.Response][]uint64{}
		h.takenIDs = map[*proto.Response][]string{}
	}
	h.takenSeq[resp] = append(h.takenSeq[resp], seq)
	h.takenIDs[resp] = append(h.takenIDs[resp], id)
}

// nextInput returns the oldest waiting user message, requeued ones first, and
// records it as carried by resp. got is a message just read from h.input
// ("" for none): it is newer than anything requeued. With nothing to take it
// returns the channel closed on the next requeue, captured under the same
// lock so no wake-up is missed.
func (h *host) nextInput(got string, resp *proto.Response) (string, bool, <-chan struct{}) {
	h.inMu.Lock()
	defer h.inMu.Unlock()
	if got != "" {
		h.inSeq++
		if len(h.front) == 0 && h.takeBusyLocked(resp) {
			h.noteTakenLocked(resp, h.inSeq, "")
			return got, true, nil
		}
		h.front = append(h.front, queuedMsg{seq: h.inSeq, text: got}) // largest seq so far
	}
	if len(h.front) == 0 || !h.takeBusyLocked(resp) {
		return "", false, h.frontSigLocked()
	}
	m := h.front[0]
	h.front = h.front[1:]
	h.noteTakenLocked(resp, m.seq, m.id)
	return m.text, true, nil
}

func (h *host) handle(pr *proto.Request, boot string) {
	resp := &proto.Response{ID: pr.ID}
	dbg("request %s op=%s args=%v", pr.ID, pr.Op, pr.Args)
	switch pr.Op { // from the web console, not agent activity
	case proto.OpInput: // typed in the web console: same as typing here
		if len(pr.Args) > 0 && pr.Args[0] == "stop" { // the stop button
			h.ui.print(cYellow + "⏺ " + cReset + L("Stop requested from the web console"))
			go h.post(map[string]any{"kind": "system", "text": "已请求 agent 停下并等待"})
			select {
			case h.input <- "[the user pressed stop in the web console] Stop what you are doing now, report briefly with dwb wait, and wait for instructions.":
			default:
			}
			h.send(resp)
			return
		}
		if pr.MsgID != "" { // durable: stored before the ack, never dropped, repeats ignored
			h.send(h.webInput(pr, func(text string) { h.showWebInput(pr, text) }))
			return
		}
		text := strings.TrimSpace(strings.Join(append([]string{pr.Stdin}, h.saveUploads(pr.Files)...), "\n"))
		for i, line := range strings.Split(text, "\n") {
			p := "> "
			if i > 0 {
				p = "  "
			}
			h.ui.print(cUserBg + p + line + " " + cReset)
		}
		h.ui.print(cDim + "  ⎿  " + L("from the web console") + cReset)
		var names []string
		for _, f := range pr.Files {
			names = append(names, f.Name)
		}
		go h.post(map[string]any{"kind": "user", "source": "web", "text": pr.Stdin, "files": names})
		select {
		case h.input <- text:
		default:
		}
		h.send(resp)
		return
	case proto.OpAnswer:
		h.webAnswer(pr)
		h.send(resp)
		return
	case proto.OpSettings:
		if !h.webSettings(pr) {
			resp.Output, resp.ExitCode = "invalid mode or above local permission limit", 126
		}
		h.send(resp)
		return
	case proto.OpTree, proto.OpPeek: // workspace browsing: read-only, no activity
		if h.daemon {
			break
		}
		if pr.Op == proto.OpTree {
			resp.Output, resp.ExitCode = h.workspaceTree(pr.Args)
		} else {
			resp.Output, resp.ExitCode = h.workspacePeek(pr.Args)
		}
		h.send(resp)
		return
	}
	if h.daemon {
		resp.Output, resp.ExitCode = h.daemonOp(pr)
		h.send(resp)
		return
	}
	if pr.Op == proto.OpUpdate {
		if len(pr.Args) != 2 || pr.Args[1] == "" || !h.readyToRestart(pr.Args[0]) {
			why := h.updateRefusal()
			if !h.ui.headless {
				why = proto.UpdateTerminal
			} else if why == "" {
				why = proto.UpdateBusy
			}
			resp.Output, resp.ExitCode = why, proto.UpdateRefusedExit
			h.send(resp)
			return
		}
		var stop bool
		resp.Output, resp.ExitCode, stop = h.updateRequest()
		if !stop {
			h.send(resp)
			return
		}
		if !h.send(resp) { // the relay may not know we stop: stay and carry on
			h.cancelUpdate()
			return
		}
		h.stopForUpdate()
		return
	}
	done := h.beginOp(pr.Op)
	if done == nil { // stopping for an update: the restarted process gets it
		dbg("request %s op=%s not started: restarting for an update", pr.ID, pr.Op)
		return
	}
	defer done()
	h.ui.setConnected()
	if pr.Op != proto.OpWait {
		h.ui.setWaiting(false) // e.g. after resuming: the agent is working again
	}
	if pr.Say != "" {
		h.ui.print(answer(pr.Say))
	}
	arg := strings.Join(pr.Args, " ")
	if msg := h.permit(pr); msg != "" {
		resp.Output, resp.ExitCode = msg, 126
		h.ui.activity("Denied", pr.Op+" "+arg, []string{msg}, true)
		resp.Steer = h.drainInputFor(resp)
		resp.BGDone = h.takeBGDone()
		h.send(resp)
		return
	}
	switch pr.Op {
	case proto.OpPing:
		resp.Output = "pong"
	case proto.OpPlan:
		resp.Output = h.plan(pr)
	case proto.OpConfirm:
		resp.Output = h.confirm(pr)
	case proto.OpContext:
		if !h.shareContext {
			resp.Output = "Automatic context sharing disabled locally (-share-context)."
			break
		}
		resp.Output = h.collectContext()
		h.ui.activity("Context", "", []string{fmt.Sprintf("shared your agent instructions and skill list (%d bytes)", len(resp.Output))}, false)
	case proto.OpRead:
		h.ui.setTool("Reading " + arg)
		resp.Output, resp.ExitCode = h.read(pr.Args)
		h.ui.activity("Read", arg, []string{readSummary(resp.Output)}, resp.ExitCode != 0)
	case proto.OpWrite:
		h.ui.setTool("Writing " + arg)
		resp.Output, resp.ExitCode = h.write(pr.Args, pr.Stdin)
		h.ui.activity("Write", arg, append([]string{firstLine(resp.Output)}, preview(pr.Stdin, "", 4)...), resp.ExitCode != 0)
	case proto.OpEdit:
		h.ui.setTool("Editing " + arg)
		resp.Output, resp.ExitCode = h.edit(pr.Args, pr.Stdin)
		detail := strings.Split(resp.Output, "\n")
		if resp.ExitCode == 0 {
			detail = append(detail, editPreview(pr.Stdin, 10)...)
		}
		h.ui.activity("Update", arg, detail, resp.ExitCode != 0)
	case proto.OpBash:
		title := "Bash"
		if strings.Contains(arg, "-bg") {
			title = "Bash (background)"
		}
		h.ui.setTool("Running " + firstLine(pr.Stdin))
		resp.Output, resp.ExitCode = h.bash(pr.Args, pr.Stdin)
		h.ui.activity(title, firstLine(pr.Stdin), bashSummary(resp.Output, resp.ExitCode), resp.ExitCode != 0)
	case proto.OpBGWait:
		h.ui.setTool("Waiting for background job " + arg)
		resp.Output, resp.ExitCode = h.bgWait(pr.Args)
		h.ui.activity("Wait", arg, bashSummary(resp.Output, resp.ExitCode), resp.ExitCode != 0)
	case proto.OpPullImg:
		resp.Output, resp.Files, resp.ExitCode = h.pullImg(pr.Args)
		h.ui.activity("Image", arg, strings.Split(strings.TrimSpace(resp.Output), "\n"), resp.ExitCode != 0)
	case proto.OpBrowser, proto.OpComputer:
		title, shown, _ := operatorActivity(pr, "", nil, 0)
		h.ui.setTool(title + " " + shown)
		resp.Output, resp.Files, resp.ExitCode = h.operator(pr)
		_, _, detail := operatorActivity(pr, resp.Output, resp.Files, resp.ExitCode)
		h.ui.activity(title, shown, detail, resp.ExitCode != 0)
	case proto.OpSay:
		h.ui.print(answer(pr.Stdin))
	case proto.OpWait:
		msg, live := h.wait(pr.ID, boot, pr.Stdin, pr.Timeout, resp)
		if !live { // its relay restarted: nobody would receive the reply
			return
		}
		defer h.holdBusy()() // its reply carries a message or job notes: no update until sent
		resp.BGDone = h.takeBGDone()
		h.send(resp, msg)
		return
	case proto.OpBye:
		if pr.Stdin != "" {
			h.ui.print(answer(pr.Stdin))
		}
		resp.Output = "[SESSION CLOSED]"
		resp.Closed = true
		h.send(resp)
		h.endSession()
	default:
		resp.Output, resp.ExitCode = "unknown op "+pr.Op, 2
	}
	h.ui.setTool("")
	resp.Steer = h.drainInputFor(resp)
	resp.BGDone = h.takeBGDone()
	h.send(resp)
}

// ---- chat ----

// wait shows the agent's answer and blocks for the user's next message. The
// agent chooses how long (its tool timeout permitting); we answer a little
// before that so the reply makes it back in time. It returns the user message
// it took, and false when it was cancelled because the relay that sent it
// restarted (the message, if any, stays for the current wait).
func (h *host) wait(id, boot, text string, timeout int, resp *proto.Response) (string, bool) {
	if strings.TrimSpace(text) != "" {
		h.ui.print(answer(text) + "\n")
	}
	cancel, done := h.openWaitFor(id, boot)
	select {
	case <-cancel:
		return "", false
	default:
	}
	h.ui.setWaiting(true)
	defer func() {
		done()
		if !h.waiting() { // another wait (the agent's retry) may still be open
			h.ui.setWaiting(false)
		}
	}()
	d := waitTimeout
	if timeout > 0 {
		d = time.Duration(max(timeout-15, 30)) * time.Second
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		msg, ok, frontSig := h.nextInput("", resp)
		if ok {
			resp.Output = userBlock(msg)
			return msg, true
		}
		select {
		case <-cancel:
			return "", false
		case <-frontSig:
		case got := <-h.input:
			if msg, ok, _ := h.nextInput(got, resp); ok {
				resp.Output = userBlock(msg)
				return msg, true
			} // stopping for an update: it stays queued
		case <-h.bgSig:
			h.bgMu.Lock()
			n := len(h.bgDone)
			h.bgMu.Unlock()
			if n > 0 {
				resp.Output = "[BG DONE]"
				return "", true
			}
		case <-timer.C:
			resp.Output = "[NO REPLY YET] the user has not replied yet; call dwb wait again"
			return "", true
		}
	}
}

func userBlock(msg string) string {
	return "=== [USER MESSAGE] ===\n" + msg + "\n=== [END USER MESSAGE] ==="
}

func (h *host) drainInput() []string { return h.drainInputFor(nil) }

// drainInputFor takes every waiting message, oldest first, as carried by resp.
func (h *host) drainInputFor(resp *proto.Response) []string {
	h.inMu.Lock()
	defer h.inMu.Unlock()
	var out []string
	for _, m := range h.front {
		out = append(out, m.text)
		h.noteTakenLocked(resp, m.seq, m.id)
	}
	h.front = nil
	for {
		select {
		case m := <-h.input:
			h.inSeq++
			out = append(out, m)
			h.noteTakenLocked(resp, h.inSeq, "")
		default:
			return out
		}
	}
}

// ---- context ----

// collectContext gathers the user's agent instruction files (global and in
// the working directory) and the name/description of every installed skill.
func (h *host) collectContext() string {
	if !h.shareContext {
		return ""
	}
	home, _ := os.UserHomeDir()
	instr := []string{
		filepath.Join(home, ".claude", "CLAUDE.md"),
		filepath.Join(home, ".codex", "AGENTS.md"),
		filepath.Join(home, "AGENTS.md"),
		filepath.Join(home, "CLAUDE.md"),
		filepath.Join(h.dir, "AGENTS.md"),
		filepath.Join(h.dir, "CLAUDE.md"),
	}
	var b strings.Builder
	seen := map[string]bool{}
	for _, p := range instr {
		if seen[p] || privatePath(p) {
			continue
		}
		seen[p] = true
		data, err := os.ReadFile(p)
		if err != nil || len(bytes.TrimSpace(data)) == 0 {
			continue
		}
		if b.Len() == 0 {
			b.WriteString("=== [USER INSTRUCTIONS] ===\n")
		}
		fmt.Fprintf(&b, "\n--- %s ---\n%s\n", p, bytes.TrimSpace(data))
	}
	// Skills are listed by directory name only: descriptions of ~150 skills
	// cost more than the instructions themselves. The agent reads a SKILL.md
	// when a name fits the task.
	var groups []string
	listed := map[string]bool{}
	for _, root := range []string{".claude/skills", ".codex/skills", ".agents/skills"} {
		matches, _ := filepath.Glob(filepath.Join(home, root, "*", "SKILL.md"))
		var names []string
		for _, m := range matches {
			if privatePath(m) {
				continue
			}
			name := filepath.Base(filepath.Dir(m))
			if !listed[name] {
				listed[name] = true
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			groups = append(groups, fmt.Sprintf("~/%s/: %s", root, strings.Join(names, ", ")))
		}
	}
	if len(groups) > 0 {
		b.WriteString("\n=== [USER SKILLS] ===\nWhen a name fits the task, dwb read <dir>/<name>/SKILL.md first.\n")
		b.WriteString(strings.Join(groups, "\n") + "\n")
	}
	if h.code != "" {
		b.WriteString("\n=== [SESSION HANDOFF] ===\n")
		b.WriteString("Recent conversation of this session, synced by dwb-host (Markdown; GAP lines mark events no longer available). Read it with dwb read when asked to take over.\n")
		b.WriteString("handoff: " + handoffPath(h.relay, h.code) + "\n")
		if h.hist != nil {
			b.WriteString(h.hist.status() + "\n")
		}
		b.WriteString("It may contain secrets from the session; only known dwb tokens/keys are masked.\n")
	}
	return b.String()
}

// ---- files ----

func (h *host) abs(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, _ := os.UserHomeDir()
		return filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(h.dir, p)
}

var rangeRe = regexp.MustCompile(`^(.*):(\d+)-(\d+)$`)

func (h *host) read(args []string) (string, int) {
	offset, limit, force := 1, maxReadLines, false
	var specs []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-force":
			force = true
		case "-offset", "-limit":
			if i+1 >= len(args) {
				return args[i] + " needs a value", 2
			}
			n, err := strconv.Atoi(args[i+1])
			if err != nil {
				return "bad number " + args[i+1], 2
			}
			if args[i] == "-offset" {
				offset = n
			} else {
				limit = n
			}
			i++
		default:
			specs = append(specs, args[i])
		}
	}
	if len(specs) == 0 {
		return "usage: read <path>[:start-end]...", 2
	}
	var b strings.Builder
	code := 0
	for _, spec := range specs {
		path, from, to := spec, offset, offset+limit-1
		if m := rangeRe.FindStringSubmatch(spec); m != nil {
			path = m[1]
			from, _ = strconv.Atoi(m[2])
			to, _ = strconv.Atoi(m[3])
		}
		p := h.abs(path)
		if privatePath(p) {
			b.WriteString("[DENIED] private host state\n")
			code = 1
			continue
		}
		if len(specs) > 1 {
			fmt.Fprintf(&b, "==> %s <==\n", p)
		}
		st, err := os.Stat(p)
		if err != nil {
			fmt.Fprintf(&b, "error: %v\n", err)
			code = 1
			continue
		}
		if st.IsDir() {
			ents, _ := os.ReadDir(p)
			for _, e := range ents {
				name := e.Name()
				if e.IsDir() {
					name += "/"
				}
				b.WriteString(name + "\n")
			}
			continue
		}
		key := fmt.Sprintf("%s:%d-%d", p, from, to)
		stamp := fmt.Sprintf("%d/%d", st.ModTime().UnixNano(), st.Size())
		h.readMu.Lock()
		same := h.reads[key] == stamp
		h.reads[key] = stamp
		h.readMu.Unlock()
		if same && !force {
			b.WriteString("[unchanged since your last read of this range; use -force to reprint]\n")
			continue
		}
		data, err := os.ReadFile(p)
		if err != nil {
			fmt.Fprintf(&b, "error: %v\n", err)
			code = 1
			continue
		}
		lines := strings.Split(string(data), "\n")
		if len(lines) > 0 && lines[len(lines)-1] == "" {
			lines = lines[:len(lines)-1]
		}
		for i := max(from, 1); i <= to && i <= len(lines); i++ {
			fmt.Fprintf(&b, "%6d\t%s\n", i, lines[i-1])
		}
		if to < len(lines) {
			fmt.Fprintf(&b, "... (%d lines total)\n", len(lines))
		}
	}
	return b.String(), code
}

func (h *host) write(args []string, content string) (string, int) {
	if len(args) != 1 {
		return "usage: write <path>", 2
	}
	p := h.abs(args[0])
	if privatePath(p) {
		return "private host state", 1
	}
	_, statErr := os.Stat(p)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err.Error(), 1
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return err.Error(), 1
	}
	verb := "updated"
	if errors.Is(statErr, os.ErrNotExist) {
		verb = "created"
	}
	return fmt.Sprintf("%s %s (%d lines, %d bytes)", verb, p, strings.Count(content, "\n"), len(content)), 0
}

type editBlock struct{ old, new string }

func parseEdit(s string) ([]editBlock, error) {
	var blocks []editBlock
	var cur *editBlock
	var old, nw []string
	state := 0 // 0 outside, 1 in OLD, 2 in NEW
	for _, line := range strings.Split(s, "\n") {
		switch {
		case state == 0 && line == "<<<<<<< OLD":
			state, old, nw = 1, nil, nil
		case state == 1 && line == "=======":
			state = 2
		case state == 2 && line == ">>>>>>> NEW":
			cur = &editBlock{old: strings.Join(old, "\n"), new: strings.Join(nw, "\n")}
			blocks = append(blocks, *cur)
			state = 0
		case state == 2 && line == "=======":
			return nil, errors.New("a block contains a bare ======= line; use write instead")
		case state == 1:
			old = append(old, line)
		case state == 2:
			nw = append(nw, line)
		}
	}
	if state != 0 {
		return nil, errors.New("unterminated edit block")
	}
	if len(blocks) == 0 {
		return nil, errors.New("no edit blocks found")
	}
	return blocks, nil
}

func (h *host) edit(args []string, spec string) (string, int) {
	all := false
	var path string
	for _, a := range args {
		if a == "-all" {
			all = true
		} else {
			path = a
		}
	}
	if path == "" {
		return "usage: edit <path> [-all]", 2
	}
	p := h.abs(path)
	if privatePath(p) {
		return "private host state", 1
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return err.Error(), 1
	}
	blocks, err := parseEdit(spec)
	if err != nil {
		return err.Error(), 2
	}
	text := string(data)
	total := 0
	var notes []string
	for i, blk := range blocks {
		if strings.TrimSpace(blk.old) == "" {
			return fmt.Sprintf("block %d: OLD is empty; nothing changed", i+1), 1
		}
		n := strings.Count(text, blk.old)
		if n > 1 && !all {
			return fmt.Sprintf("block %d: OLD text matches %d places; add context or use -all; nothing changed", i+1, n), 1
		}
		if n > 0 {
			text = replaceExact(text, blk, all)
			total += n
			continue
		}
		var err error
		text, n, err = replaceFuzzy(text, blk, all)
		if err != nil {
			return fmt.Sprintf("block %d: %v; nothing changed", i+1, err), 1
		}
		total += n
		notes = append(notes, fmt.Sprintf("block %d matched ignoring leading/trailing whitespace; NEW re-indented to the file's style, check with read", i+1))
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		return err.Error(), 1
	}
	out := fmt.Sprintf("edited %s: %d block(s), %d replacement(s)", p, len(blocks), total)
	if len(notes) > 0 {
		out += "\n" + strings.Join(notes, "\n")
	}
	return out, 0
}

// replaceExact replaces OLD with NEW. When NEW is empty and OLD covered whole
// lines, the now-blank line is removed too instead of being left behind.
func replaceExact(text string, blk editBlock, all bool) string {
	from := 0
	for {
		i := strings.Index(text[from:], blk.old)
		if i < 0 {
			return text
		}
		i += from
		j := i + len(blk.old)
		if blk.new == "" {
			ls := strings.LastIndex(text[:i], "\n") + 1
			le := strings.Index(text[j:], "\n")
			if le < 0 {
				le = len(text) - j
			}
			if strings.TrimSpace(text[ls:i]) == "" && strings.TrimSpace(text[j:j+le]) == "" {
				i, j = ls, min(j+le+1, len(text))
			}
		}
		text = text[:i] + blk.new + text[j:]
		from = i + len(blk.new)
		if !all {
			return text
		}
	}
}

func indentOf(s string) string {
	return s[:len(s)-len(strings.TrimLeft(s, " \t"))]
}

func firstIndent(lines []string) (string, bool) {
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			return indentOf(l), true
		}
	}
	return "", false
}

// replaceFuzzy matches OLD line by line ignoring leading/trailing whitespace,
// then rewrites NEW's indentation from OLD's style to the file's style.
func replaceFuzzy(text string, blk editBlock, all bool) (string, int, error) {
	fileLines := strings.Split(text, "\n")
	oldLines := strings.Split(blk.old, "\n")
	var hits []int
	for i := 0; i+len(oldLines) <= len(fileLines); i++ {
		ok := true
		for k, ol := range oldLines {
			if strings.TrimSpace(fileLines[i+k]) != strings.TrimSpace(ol) {
				ok = false
				break
			}
		}
		if ok {
			hits = append(hits, i)
			i += len(oldLines) - 1
		}
	}
	switch {
	case len(hits) == 0:
		return text, 0, errors.New("OLD text not found")
	case len(hits) > 1 && !all:
		return text, 0, fmt.Errorf("OLD text matches %d places after ignoring whitespace; add context or use -all", len(hits))
	}
	var newLines []string
	if blk.new != "" {
		newLines = strings.Split(blk.new, "\n")
	}
	oldIndent, _ := firstIndent(oldLines)
	for h := len(hits) - 1; h >= 0; h-- {
		at := hits[h]
		fileIndent, _ := firstIndent(fileLines[at : at+len(oldLines)])
		repl := make([]string, len(newLines))
		for k, nl := range newLines {
			if strings.HasPrefix(nl, oldIndent) && strings.TrimSpace(nl) != "" {
				nl = fileIndent + convertIndent(strings.TrimPrefix(nl, oldIndent), indentOf(nl)[len(oldIndent):], fileIndent)
			}
			repl[k] = nl
		}
		fileLines = append(fileLines[:at], append(repl, fileLines[at+len(oldLines):]...)...)
	}
	return strings.Join(fileLines, "\n"), len(hits), nil
}

// convertIndent turns extra indentation written with spaces into tabs when the
// file indents with tabs (one tab per 4 spaces), and vice versa.
func convertIndent(rest, extra, fileIndent string) string {
	body := rest[len(extra):]
	switch {
	case strings.Contains(fileIndent, "\t") && !strings.Contains(extra, "\t"):
		extra = strings.Repeat("\t", len(extra)/4) + strings.Repeat(" ", len(extra)%4)
	case strings.HasPrefix(fileIndent, " ") && strings.Contains(extra, "\t"):
		extra = strings.ReplaceAll(extra, "\t", "    ")
	}
	return extra + body
}

// ---- commands ----

func (h *host) bash(args []string, script string) (string, int) {
	timeout, bg := defaultBashSec, false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-bg":
			bg = true
		case "-timeout":
			if i+1 < len(args) {
				timeout, _ = strconv.Atoi(args[i+1])
				i++
			}
		}
	}
	timeout = min(max(timeout, 1), maxBashSec)
	cmd := shellCommand(script, h.dir)
	if bg {
		return h.startBG(cmd)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		return err.Error(), 1
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return out.String(), exitCode(err)
	case <-time.After(time.Duration(timeout) * time.Second):
		killTree(cmd.Process.Pid, true)
		<-done
		return out.String() + fmt.Sprintf("\n[timed out after %ds]", timeout), 124
	}
}

func (h *host) startBG(cmd *exec.Cmd) (string, int) {
	home, _ := os.UserHomeDir()
	logDir := filepath.Join(home, ".dwb-host", "logs")
	_ = os.MkdirAll(logDir, 0o700)
	logPath := filepath.Join(logDir, time.Now().Format("20060102-150405.000")+".log")
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err.Error(), 1
	}
	cmd.Stdout, cmd.Stderr = f, f
	if err := cmd.Start(); err != nil {
		f.Close()
		return err.Error(), 1
	}
	job := &bgJob{pid: cmd.Process.Pid, logPath: logPath, done: make(chan struct{})}
	h.bgMu.Lock()
	h.bgJobs[job.pid] = job
	h.bgMu.Unlock()
	go func() {
		job.exit = exitCode(cmd.Wait())
		f.Close()
		note := fmt.Sprintf("pid %d exited %d, log %s\n%s", job.pid, job.exit, logPath, tail(logPath, 20))
		h.bgMu.Lock() // the note is queued before the job reads as done (update safety)
		h.bgDone = append(h.bgDone, note)
		h.bgMu.Unlock()
		close(job.done)
		select {
		case h.bgSig <- struct{}{}:
		default:
		}
	}()
	return fmt.Sprintf("started pid %d\nlog:  %s\ntail: tail -f %s\nstop: kill -- -%d", job.pid, logPath, logPath, job.pid), 0
}

func tail(path string, n int) string {
	data, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

func (h *host) takeBGDone() []string {
	h.bgMu.Lock()
	defer h.bgMu.Unlock()
	out := h.bgDone
	h.bgDone = nil
	return out
}

func (h *host) bgWait(args []string) (string, int) {
	timeout, pid := 120, 0
	for i := 0; i < len(args); i++ {
		if args[i] == "-timeout" && i+1 < len(args) {
			timeout, _ = strconv.Atoi(args[i+1])
			i++
		} else {
			pid, _ = strconv.Atoi(args[i])
		}
	}
	timeout = min(max(timeout, 1), maxBashSec)
	h.bgMu.Lock()
	var jobs []*bgJob
	for p, j := range h.bgJobs {
		if pid == 0 || p == pid {
			jobs = append(jobs, j)
		}
	}
	h.bgMu.Unlock()
	if len(jobs) == 0 {
		return "no such background job", 2
	}
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].pid < jobs[b].pid })
	finished := make(chan *bgJob, len(jobs))
	for _, j := range jobs {
		go func(j *bgJob) { <-j.done; finished <- j }(j)
	}
	select {
	case j := <-finished:
		return fmt.Sprintf("pid %d exited %d\n%s", j.pid, j.exit, tail(j.logPath, 20)), j.exit
	case <-time.After(time.Duration(timeout) * time.Second):
		return "[STILL RUNNING]", 0
	case msg := <-h.input:
		h.inMu.Lock() // leave it for the steer drain, behind older requeued ones, ahead of newer input
		h.inSeq++
		h.pushFrontLocked(queuedMsg{seq: h.inSeq, text: msg})
		h.inMu.Unlock()
		return "[WAIT INTERRUPTED] the user sent a message", 0
	}
}

func (h *host) pullImg(args []string) (string, []proto.File, int) {
	raw, maxSide := false, 1568
	var paths []string
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-raw":
			raw = true
		case "-max":
			if i+1 < len(args) {
				maxSide, _ = strconv.Atoi(args[i+1])
				i++
			}
		default:
			paths = append(paths, args[i])
		}
	}
	var files []proto.File
	var b strings.Builder
	code := 0
	for _, p := range paths {
		data, err := h.loadImage(h.abs(p), raw, maxSide)
		if err != nil {
			fmt.Fprintf(&b, "%s: %v\n", p, err)
			code = 1
			continue
		}
		files = append(files, proto.File{Name: filepath.Base(p), Data: data})
		fmt.Fprintf(&b, "%s (%d bytes)\n", p, len(data))
	}
	return b.String(), files, code
}

// loadImage shrinks the long side with sips (macOS) when available.
func (h *host) loadImage(p string, raw bool, maxSide int) ([]byte, error) {
	if privatePath(p) {
		return nil, os.ErrPermission
	}
	if raw {
		return os.ReadFile(p)
	}
	if _, err := exec.LookPath("sips"); err != nil {
		return os.ReadFile(p)
	}
	tmp, err := os.CreateTemp("", "dwb-img-*"+filepath.Ext(p))
	if err != nil {
		return nil, err
	}
	tmp.Close()
	defer os.Remove(tmp.Name())
	src, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	dst, _ := os.Create(tmp.Name())
	_, err = io.Copy(dst, src)
	src.Close()
	dst.Close()
	if err != nil {
		return nil, err
	}
	if err := exec.Command("sips", "-Z", strconv.Itoa(maxSide), tmp.Name()).Run(); err != nil {
		return os.ReadFile(p)
	}
	return os.ReadFile(tmp.Name())
}

// joinMessage is what the user pastes to the agent. It asks for a review
// step: download the script, read it, and only then run it, so the agent can
// check the listed side effects and checksums instead of running blind.
func joinMessage(relay, code string) string {
	return joinprompt.Message(lang, relay, code)
}

// announce says plainly whether the connection to the relay worked, and to
// which account the session belongs (a session without one never shows up in
// anybody's web console).
func (h *host) announce(owner, web string, resumed bool) {
	dbg("connected: relay=%s owner=%q web=%s resumed=%v", h.relay, owner, web, resumed)
	acct := owner
	if acct == "" {
		acct = cYellow + L("none (started without -key: it will NOT show in your web account)") + cReset
	}
	h.ui.print(cGreen + "✓ " + cReset + fmt.Sprintf(L("Connected to %s"), h.relay) + " · " + fmt.Sprintf(L("account: %s"), acct) + "\n  " + cDim + fmt.Sprintf(L("web console: %s"), web) + cReset)
}
