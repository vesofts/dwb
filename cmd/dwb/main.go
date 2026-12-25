// dwb is the agent-side client. It never touches the user's machine directly:
// every command becomes a proto.Request sent to the relay, which forwards it
// to the paired dwb-host and returns the host's proto.Response.
//
// Session state lives in ./.dwb/session.json (created by `dwb join`), long
// outputs and pulled images under ./.dwb/out/.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

const (
	stateDir   = ".dwb"
	maxInline  = 8 * 1024
	headTailSz = 3 * 1024
)

type session struct {
	Relay       string `json:"relay"`
	ClientToken string `json:"client_token"`
	HostInfo    string `json:"host_info"`
}

const usage = `usage (any command but say/wait/bye takes -say 'note' to show progress first):
  dwb join <relay-url> <code>
  dwb mcp [--key dwbk_...] [--relay https://getdwb.com]
  dwb setup [--key dwbk_...] [--relay https://getdwb.com]
  dwb read <path>[:start-end]... [-offset N] [-limit N] [-force]
  dwb write <path>            < content
  dwb edit <path> [-all]      < OLD/NEW blocks
  dwb bash [-timeout s] [-bg] < script
  dwb bg-wait [pid] [-timeout s]
  dwb pull-img <path>... [-raw] [-max N]
  dwb say <message...>        (or < message)
  dwb wait                    < answer
  dwb plan                    < plan (Markdown): ask the user to approve it
  dwb confirm <question> [-options 'A|B|C']: ask the user a question
  dwb phone <tool> ...        operate the user's phone (see dwb help phone)
  dwb browser <cmd> ...       operate a real browser on the user's computer (see dwb help browser)
  dwb computer <tool> ...     operate the user's desktop apps (see dwb help computer)
  dwb bye                     < farewell
  dwb ping
  dwb help [command]`

// help is printed locally, so the agent only pays for details it asks for.
var help = map[string]string{
	"read": `dwb read <path>[:start-end]... [-offset N] [-limit N] [-force]
Numbered lines, max 2000 per file by default; several files/ranges per call.
A directory path lists its entries. Rereading an unchanged range prints a
one-line notice instead of the content; -force reprints it.`,
	"write": `dwb write <path> < content
Writes the whole file from stdin and creates parent directories.`,
	"edit": `dwb edit <path> [-all] < blocks
Block format, one or more per call, applied in order, all-or-nothing:
  <<<<<<< OLD
  exact original text
  =======
  replacement
  >>>>>>> NEW
OLD must be unique unless -all. Without an exact match, lines are matched
ignoring surrounding whitespace and NEW is re-indented to the file's style
(re-read to verify). Empty NEW deletes whole lines. A bare ======= line in
OLD or NEW is not allowed; use write.`,
	"bash": `dwb bash [-timeout s] < script
Fresh non-interactive bash in the host working directory, empty stdin (sudo
passwords, git credentials, ssh prompts fail). Default 300s, max 540s; exit
code passes through, 124 on timeout. Output over 8KB is cut to head/tail and
saved in full under .dwb/out/. Prefer narrow commands (rg -l, --max-count).
dwb bash -bg < script: long-running jobs; prints pid, log path, stop command.
Do not use & or nohup.`,
	"bg-wait": `dwb bg-wait [pid] [-timeout s]
Waits for a background job (any when no pid). Default 120s, max 540s.
[STILL RUNNING] and [WAIT INTERRUPTED] (user spoke) are not errors. Do not poll
with sleep: finished jobs are also reported as [BG DONE] on the next output.`,
	"pull-img": `dwb pull-img <path>... [-raw] [-max N]
Copies images to .dwb/out/img/ (long side shrunk to 1568 unless -raw); open
the printed local path with your own image reader.`,
	"wait": `dwb wait [-timeout s] < answer
Sends your answer (Markdown) and blocks for the next message, default 540s
(keep it under your tool timeout). [USER MESSAGE] handle it; [NO REPLY YET]
call dwb wait again with no content (also while the user's dwb-host is
offline: the session survives and they can resume it); [BG DONE] a job ended;
[SESSION CLOSED] run dwb bye once and stop; [SESSION REPLACED] another agent
joined this session: stop at once, without dwb bye and without joining again.`,
	"plan": `dwb plan < plan
Shows your plan (Markdown) to the user as an approval dialog in their terminal
and web console and blocks for the decision, up to 540s. [PLAN APPROVED] go
ahead; [PLAN REJECTED] feedback: revise and present again; [NO DECISION YET]
run the same command again.`,
	"confirm": `dwb confirm <question> [-options 'A|B|C'] [< details]
Asks the user one question as a dialog (yes/no, or the given options) and
blocks for the answer, up to 540s. Prints [ANSWER] <choice> and any text they
added; [NO DECISION YET] run the same command again.`,
	"bye": `dwb bye < farewell
Closes the user's terminal. Only when the user ends the session or after
[SESSION CLOSED].`,
	"phone":    phoneUsage,
	"browser":  browserUsage,
	"computer": computerUsage,
}

const phoneUsage = `dwb phone <tool> ... — operate the user's phone (Mika executor):
  dwb phone help              what this phone allows right now (per-tool grants)
  dwb phone screenshot        the current screen as a PNG (saved under .dwb/out/)
  dwb phone ui                elements of Mika's agent display: refs + 0-999 coordinates
  dwb phone tap <x> <y>       tap on the 0-999 grid (from dwb phone ui)
  dwb phone swipe <x1> <y1> <x2> <y2> [ms]   0-999 grid
  dwb phone text <text>       type text into the focused field ('-' reads stdin)
  dwb phone key back|home     press a system key
  dwb phone open <package>    launch an app by package name (open one before tap/swipe)
  dwb phone apps              list launchable apps
  dwb phone memory read <words>
  dwb phone memory write <fact|preference|procedure> '{"content":"...","quote":"<user's exact words>"}'
                              (or the JSON on stdin)
  dwb phone memory delete '{"id":"...","quote":"<user's exact words>"}'
Memory write/delete only work for calls bound to a phone-hosted session; the
quote must be the user's own words from that session. Payments and
irreversible steps are refused for remote agents: hand them to the user with
dwb wait. The user's phone is their personal device: stay inside what the user
asked for, prefer ui + tap over blind coordinates, and never read or write
memory beyond the task. [PHONE OFFLINE] means the executor app is not running.`

// stdinReader is readStdin, swappable in tests.
var stdinReader = readStdin

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	op, args := os.Args[1], os.Args[2:]
	switch op {
	case "join":
		os.Exit(join(args))
	case "mcp":
		os.Exit(runMCP(args))
	case "setup":
		os.Exit(runSetup(args))
	case "help", "-h", "--help":
		if len(args) > 0 && help[args[0]] != "" {
			fmt.Println(help[args[0]])
		} else {
			fmt.Println(usage)
		}
		return
	}
	say, args := takeSay(args)
	s, err := loadSession()
	if err != nil {
		fmt.Fprintln(os.Stderr, "not joined:", err)
		os.Exit(2)
	}
	req := &proto.Request{Op: op, Args: args, Timeout: 60, Say: say}
	switch op {
	case proto.OpWrite, proto.OpEdit, proto.OpBash, proto.OpWait, proto.OpBye, proto.OpPlan:
		req.Stdin = readStdin()
	case proto.OpConfirm:
		if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice == 0 {
			req.Stdin = readStdin()
		}
	case proto.OpSay:
		req.Stdin, req.Args, req.Say = strings.Join(args, " "), nil, ""
		if strings.TrimSpace(req.Stdin) == "" { // dwb say <<'EOF' … EOF
			req.Stdin = readStdin()
		}
		if strings.TrimSpace(req.Stdin) == "" {
			fmt.Fprintln(os.Stderr, "dwb say: empty message (pass it as arguments or on stdin)")
			os.Exit(2)
		}
	case proto.OpPhone:
		if err := phoneArgs(req, args); err != nil {
			fmt.Fprintln(os.Stderr, err)
			fmt.Fprintln(os.Stderr, phoneUsage)
			os.Exit(2)
		}
	case proto.OpBrowser, proto.OpComputer:
		if err := operatorArgs(req, op, args); err != nil {
			fmt.Fprintln(os.Stderr, err)
			fmt.Fprintln(os.Stderr, help[op])
			os.Exit(2)
		}
	case proto.OpRead, proto.OpBGWait, proto.OpPullImg, proto.OpPing:
	default:
		fmt.Fprintln(os.Stderr, usage)
		os.Exit(2)
	}
	switch op {
	case proto.OpBash:
		req.Timeout = 540
		if hasFlag(args, "-bg") {
			req.Timeout = 30
		} else if t := flagInt(args, "-timeout"); t > 0 {
			req.Timeout = t
		}
	case proto.OpBGWait:
		req.Timeout = 540
		if t := flagInt(args, "-timeout"); t > 0 {
			req.Timeout = t
		}
	case proto.OpWait, proto.OpPlan, proto.OpConfirm:
		// as long as a typical agent tool call may block (10 min), minus margin
		req.Timeout = 540
		if t := flagInt(args, "-timeout"); t > 0 {
			req.Timeout = t
		}
	case proto.OpPullImg:
		req.Timeout = 120
	case proto.OpPhone:
		req.Timeout = 120 // screenshots and UI dumps take a moment on the phone
	case proto.OpBrowser, proto.OpComputer:
		req.Timeout = 120 // page loads and window snapshots can be slow
	}
	resp, err := s.callWithAcks(req)
	if err != nil {
		fmt.Fprintln(os.Stderr, "relay error:", err)
		os.Exit(1)
	}
	code, werr := renderAgentResult(os.Stdout, os.Stderr, resp)
	if werr == nil && resp.Inbox == "" {
		s.ackPrinted(resp.MsgIDs) // only what reached the agent's output
	}
	os.Exit(code)
}

// takeSay removes "-say <note>" from args so a progress note rides along with
// the command instead of costing a separate call.
func takeSay(args []string) (string, []string) {
	for i, a := range args {
		if a == "-say" && i+1 < len(args) {
			return args[i+1], append(append([]string{}, args[:i]...), args[i+2:]...)
		}
	}
	return "", args
}

func readStdin() string {
	if st, _ := os.Stdin.Stat(); st.Mode()&os.ModeCharDevice != 0 {
		return ""
	}
	b, _ := io.ReadAll(os.Stdin)
	return string(b)
}

func hasFlag(args []string, f string) bool {
	for _, a := range args {
		if a == f {
			return true
		}
	}
	return false
}

func flagInt(args []string, f string) int {
	for i, a := range args {
		if a == f && i+1 < len(args) {
			n, _ := strconv.Atoi(args[i+1])
			return n
		}
	}
	return 0
}

func join(args []string) int {
	if len(args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: dwb join <relay-url> <code>")
		return 2
	}
	relay := strings.TrimRight(args[0], "/")
	body, _ := json.Marshal(proto.JoinReq{Code: args[1]})
	resp, err := http.Post(relay+"/v1/client/join", "application/json", bytes.NewReader(body))
	if err != nil {
		fmt.Fprintln(os.Stderr, "join:", err)
		return 1
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(resp.Body)
		fmt.Fprintf(os.Stderr, "join failed: %s %s", resp.Status, msg)
		return 1
	}
	var jr proto.JoinResp
	if err := json.NewDecoder(resp.Body).Decode(&jr); err != nil {
		fmt.Fprintln(os.Stderr, "join:", err)
		return 1
	}
	s := session{Relay: relay, ClientToken: jr.ClientToken, HostInfo: jr.HostInfo}
	_ = os.MkdirAll(stateDir, 0o700)
	data, _ := json.MarshalIndent(s, "", "  ")
	if err := os.WriteFile(filepath.Join(stateDir, "session.json"), data, 0o600); err != nil {
		fmt.Fprintln(os.Stderr, "join:", err)
		return 1
	}
	fmt.Printf("joined: %s\n", jr.HostInfo)
	if ctx, err := s.call(&proto.Request{Op: proto.OpContext, Timeout: 30}); err == nil && strings.TrimSpace(ctx.Output) != "" {
		p := saveOut("", "context.md", []byte(ctx.Output))
		fmt.Printf("user instructions and skills: %s (%d bytes); read it after the first user message\n", p, len(ctx.Output))
		s.printExtras(os.Stdout, ctx)
	} else if err == nil {
		s.printExtras(os.Stdout, ctx)
	}
	fmt.Println("next: dwb wait </dev/null")
	return 0
}

func loadSession() (*session, error) {
	data, err := os.ReadFile(filepath.Join(stateDir, "session.json"))
	if err != nil {
		return nil, err
	}
	var s session
	return &s, json.Unmarshal(data, &s)
}

// call sends the request, then keeps polling for the result while the relay
// reports it pending, so no single HTTP request outlives a proxy timeout.
func (s *session) call(req *proto.Request) (*proto.Response, error) {
	resp, err := s.post("/v1/client/call", req)
	for err == nil && resp.Pending {
		resp, err = s.post("/v1/client/result", map[string]string{"id": resp.ID})
	}
	return resp, err
}

func (s *session) post(path string, v any) (*proto.Response, error) {
	body, _ := json.Marshal(v)
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		hr, _ := http.NewRequest("POST", s.Relay+path, bytes.NewReader(body))
		hr.Header.Set("Authorization", "Bearer "+s.ClientToken)
		hr.Header.Set("Content-Type", "application/json")
		hr.Header.Set(proto.HeaderClientAck, "1")
		hr.Header.Set(proto.HeaderClientReminder, "1")
		resp, err := (&http.Client{Timeout: 70 * time.Second}).Do(hr)
		if err != nil {
			lastErr = err
		} else {
			if resp.StatusCode == http.StatusOK {
				var out proto.Response
				err = json.NewDecoder(resp.Body).Decode(&out)
				resp.Body.Close()
				return &out, err
			}
			msg, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			lastErr = fmt.Errorf("%s %s", resp.Status, bytes.TrimSpace(msg))
			// retrying a new call could run it twice; only result polls are safe to repeat
			if path != "/v1/client/result" || resp.StatusCode < 500 {
				return nil, lastErr
			}
		}
		if path != "/v1/client/result" {
			return nil, lastErr
		}
		time.Sleep(2 * time.Second)
	}
	return nil, lastErr
}

// renderTo prints r exactly as before, in one write, and reports whether it
// got through (a closed pipe means the agent did not get it: no ack).
func renderTo(w io.Writer, r *proto.Response) (int, error) {
	var buf bytes.Buffer
	code := render(&buf, r)
	if buf.Len() == 0 {
		return code, nil
	}
	_, err := w.Write(buf.Bytes())
	if f, ok := w.(*os.File); ok && err == nil {
		_ = f.Sync() // a pipe or terminal returns an error here; not a failure
	}
	return code, err
}

func renderAgentResult(stdout, stderr io.Writer, r *proto.Response) (int, error) {
	code, err := renderTo(stdout, r)
	if r.Reminder != "" {
		fmt.Fprintln(stderr, "[DWB REMINDER]", r.Reminder)
	}
	return code, err // only the original output determines message ACKs
}

func render(w io.Writer, r *proto.Response) int {
	out := r.Output
	if len(out) > maxInline {
		p := saveOut("out", time.Now().Format("20060102-150405")+".txt", []byte(out))
		out = out[:headTailSz] + fmt.Sprintf("\n\n... [%d bytes omitted, full output: %s] ...\n\n", len(out)-2*headTailSz, p) + out[len(out)-headTailSz:]
	}
	if out != "" {
		fmt.Fprintln(w, strings.TrimRight(out, "\n"))
	}
	for _, f := range r.Files {
		p := saveOut(filepath.Join("out", "img"), time.Now().Format("150405.000")+"-"+f.Name, f.Data)
		fmt.Fprintf(w, "[IMAGE] %s → %s\n", f.Name, p)
	}
	for _, s := range r.Steer {
		fmt.Fprintf(w, "\n=== [USER STEER] ===\n%s\n=== [END USER STEER] ===\n", s)
	}
	for _, b := range r.BGDone {
		fmt.Fprintf(w, "\n=== [BG DONE] ===\n%s\n=== [END BG DONE] ===\n", b)
	}
	// a replaced session is not closed: [SESSION CLOSED] would tell this
	// agent to run dwb bye, which belongs to the agent that joined last
	if r.Closed && !strings.Contains(out, "[SESSION CLOSED]") && !strings.Contains(out, "[SESSION REPLACED]") {
		fmt.Fprintln(w, "[SESSION CLOSED]")
	}
	return r.ExitCode
}

// saveOut keeps screenshots and command output private to the user: the
// directory is 0700 and the file 0600 even if either already existed with
// looser bits, and a file (or symlink) already at the path is replaced, not
// written through.
func saveOut(sub, name string, data []byte) string {
	dir := filepath.Join(stateDir, sub)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.Chmod(dir, 0o700)
	p := filepath.Join(dir, filepath.Base(name))
	if f, err := os.CreateTemp(dir, ".save-*"); err == nil {
		_, werr := f.Write(data)
		cerr := f.Close()
		if werr != nil || cerr != nil || os.Rename(f.Name(), p) != nil {
			_ = os.Remove(f.Name())
		}
	}
	abs, _ := filepath.Abs(p)
	return abs
}

// phoneArgs validates `dwb phone <tool> ...` against the Mika phone bridge
// contract (androidv2-mika MikaPhoneBridge) and fills the request: typed text
// and memory JSON may come from stdin, coordinates are checked against Mika's
// 0-999 grid here so the phone gets a well-formed call.
func phoneArgs(req *proto.Request, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: dwb phone <tool> ...")
	}
	tool, rest := args[0], args[1:]
	bad := func(want string) error {
		return fmt.Errorf("usage: dwb phone %s", want)
	}
	switch tool {
	case "help", "screenshot", "ui", "apps":
		if len(rest) != 0 {
			return bad(tool + " takes no arguments")
		}
	case "tap":
		if len(rest) != 2 || !allGrid(rest) {
			return bad("tap <x> <y>  (integers on Mika's 0-999 grid, see dwb phone ui)")
		}
	case "swipe":
		if (len(rest) != 4 && len(rest) != 5) || !allGrid(rest[:4]) {
			return bad("swipe <x1> <y1> <x2> <y2> [ms]  (integers on Mika's 0-999 grid)")
		}
		if len(rest) == 5 {
			if ms, err := strconv.Atoi(rest[4]); err != nil || ms <= 0 {
				return bad("swipe <x1> <y1> <x2> <y2> [ms]  (ms a positive integer)")
			}
		}
	case "text":
		if len(rest) == 0 || (len(rest) == 1 && rest[0] == "-") {
			req.Stdin = stdinReader()
			if strings.TrimSpace(req.Stdin) == "" {
				return fmt.Errorf("dwb phone text: empty (pass the text as arguments or on stdin)")
			}
			req.Args = []string{"text"}
			return nil
		}
		req.Args = []string{"text", strings.Join(rest, " ")}
		return nil
	case "key":
		switch {
		case len(rest) != 1:
			return bad("key back|home")
		case rest[0] != "back" && rest[0] != "home":
			return fmt.Errorf("dwb phone key: unknown key %q (back|home)", rest[0])
		}
	case "open":
		if len(rest) != 1 || !packageRe.MatchString(rest[0]) {
			return bad("open <package>  (e.g. com.example.app, see dwb phone apps)")
		}
	case "memory":
		return phoneMemoryArgs(req, rest)
	default:
		return fmt.Errorf("dwb phone: unknown tool %q (see dwb help phone)", tool)
	}
	return nil
}

var packageRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_]*(\.[A-Za-z0-9_]+)+$`)

var memoryKinds = map[string]bool{"fact": true, "preference": true, "procedure": true}

func phoneMemoryArgs(req *proto.Request, rest []string) error {
	bad := func(want string) error { return fmt.Errorf("usage: dwb phone memory %s", want) }
	if len(rest) == 0 {
		return bad("read <words> | write <fact|preference|procedure> <json> | delete <json>")
	}
	switch rest[0] {
	case "list":
		return fmt.Errorf("dwb phone memory list: Mika's memory is searched, not listed; use dwb phone memory read <words>")
	case "read":
		q := strings.TrimSpace(strings.Join(rest[1:], " "))
		if q == "" {
			return bad("read <words>")
		}
		req.Args = []string{"memory", "read", q}
	case "write":
		const want = `write <fact|preference|procedure> '{"content":"...","quote":"..."}'  (or the JSON on stdin)`
		if len(rest) < 2 || len(rest) > 3 {
			return bad(want)
		}
		if !memoryKinds[rest[1]] {
			return fmt.Errorf("dwb phone memory write: unknown kind %q (fact|preference|procedure)", rest[1])
		}
		var raw string
		if len(rest) == 3 && rest[2] != "-" {
			raw = rest[2]
		} else {
			raw = stdinReader()
		}
		obj, err := memoryJSON(raw)
		if err != nil {
			return fmt.Errorf("dwb phone memory write: %v; %s", err, want)
		}
		if s, _ := obj["content"].(string); strings.TrimSpace(s) == "" {
			return fmt.Errorf(`dwb phone memory write: the JSON needs a non-empty "content"`)
		}
		if s, _ := obj["quote"].(string); strings.TrimSpace(s) == "" {
			return fmt.Errorf(`dwb phone memory write: the JSON needs "quote" (the user's exact words in this session)`)
		}
		req.Args, req.Stdin = []string{"memory", "write", rest[1], strings.TrimSpace(raw)}, ""
	case "delete":
		const want = `delete '{"id":"...","quote":"..."}'`
		if len(rest) != 2 {
			return bad(want)
		}
		obj, err := memoryJSON(rest[1])
		if err != nil {
			return fmt.Errorf("dwb phone memory delete: %v; %s", err, want)
		}
		if s, _ := obj["id"].(string); strings.TrimSpace(s) == "" {
			return fmt.Errorf(`dwb phone memory delete: the JSON needs "id" (from dwb phone memory read)`)
		}
		if s, _ := obj["quote"].(string); strings.TrimSpace(s) == "" {
			return fmt.Errorf(`dwb phone memory delete: the JSON needs "quote" (the user's exact words in this session)`)
		}
		req.Args = []string{"memory", "delete", strings.TrimSpace(rest[1])}
	default:
		return fmt.Errorf("dwb phone memory: unknown subcommand %q (read|write|delete)", rest[0])
	}
	return nil
}

func memoryJSON(raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, fmt.Errorf("empty JSON")
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("not a JSON object")
	}
	return obj, nil
}

// allGrid reports whether every s is an integer on Mika's 0-999 grid.
func allGrid(ss []string) bool {
	for _, s := range ss {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 || n > 999 {
			return false
		}
	}
	return true
}
