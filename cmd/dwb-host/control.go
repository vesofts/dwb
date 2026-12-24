package main

// Control of what the agent may do, and questions to the user.
//
// One permission mode per session (modelled on the modes of Claude Code and
// Codex, as presented by Paseo):
//
//	plan   read only: the agent presents a plan (dwb plan); approval can switch to edits within local policy
//	ask    reads are free; every write and command waits for approval (default)
//	edits  writes inside the session directory are free; commands and other writes ask
//	full   everything runs without asking (local opt-in)
//
// Approvals, plans (dwb plan) and questions (dwb confirm) are "asks": shown
// in this terminal and in the web console at the same time, answered in
// whichever the user uses first.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/vesofts/dwb/internal/joinprompt"
	"github.com/vesofts/dwb/internal/proto"
)

type ask struct {
	id      string
	kind    string // approval | plan | confirm
	title   string
	text    string
	options []string
	ch      chan decision
}

type decision struct {
	Decision string // allow | deny | always (approval); approve | reject (plan); the option or yes/no (confirm)
	Text     string // feedback or reason
	By       string // terminal | web
}

type control struct {
	mu      sync.Mutex
	mode    string
	maximum string
	asks    []*ask // open, oldest first
}

const defaultMode = "ask"

// defaultMaximum is the highest mode the web console can switch a session to
// when no permission flag limits it. Sessions still start in defaultMode;
// switching up needs an explicit answer from the user.
const defaultMaximum = "full"

var modeRank = map[string]int{"plan": 1, "ask": 2, "edits": 3, "full": 4}

func allowedMode(mode, maximum string) bool {
	if maximum == "" {
		maximum = defaultMode
	}
	return modeRank[mode] > 0 && modeRank[mode] <= modeRank[maximum]
}

var modeNames = map[string]string{
	"plan":  "plan mode (read only, plan first)",
	"ask":   "always ask",
	"edits": "accept edits in this directory",
	"full":  "full access",
}

// post sends a structured event (ask, answer, settings, user) to the web console.
func (h *host) post(ev map[string]any) {
	body, _ := json.Marshal(ev)
	req, _ := http.NewRequest("POST", h.relay+"/v1/host/event", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+h.token)
	_ = signDevice(req, body)
	req.Header.Set("Content-Type", "application/json")
	if r, err := h.http.Do(req); err == nil {
		r.Body.Close()
	}
}

// event reports a typed message; when no agent is connected, it tells the
// user how to bring one back.
func (h *host) event(source, text string) {
	body, _ := json.Marshal(map[string]any{"kind": "user", "source": source, "text": text})
	req, _ := http.NewRequest("POST", h.relay+"/v1/host/event", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+h.token)
	_ = signDevice(req, body)
	req.Header.Set("Content-Type", "application/json")
	r, err := h.http.Do(req)
	if err != nil {
		return
	}
	defer r.Body.Close()
	var st struct {
		AgentOnline *bool  `json:"agent_online"`
		Code        string `json:"code"`
	}
	if json.NewDecoder(r.Body).Decode(&st) == nil && st.AgentOnline != nil && !*st.AgentOnline {
		h.ui.print(cYellow + "⏺ " + cReset + L("The cloud agent is not connected; your message will be delivered when it returns. On the agent side send: ") + cBold + joinprompt.Continue(lang, st.Code) + cReset)
	}
}

// ceiling is the highest mode the web console or a session started from it can
// reach: set at start (-max-mode, or the default) and by the terminal. A host
// that never set one stays at defaultMode.
func (h *host) ceiling() string {
	h.ctl.mu.Lock()
	defer h.ctl.mu.Unlock()
	if modeRank[h.ctl.maximum] == 0 {
		return defaultMode
	}
	return h.ctl.maximum
}

func (h *host) mode() string {
	h.ctl.mu.Lock()
	defer h.ctl.mu.Unlock()
	if modeNames[h.ctl.mode] == "" {
		return defaultMode
	}
	return h.ctl.mode
}

// publishSettings tells the web console the current permission mode.
func (h *host) publishSettings() {
	mode := h.mode()
	h.post(map[string]any{"kind": "settings", "mode": mode, "auto": mode == "edits", "full": mode == "full"})
}

// setMode changes the permission mode and reports it everywhere.
func (h *host) setMode(mode, by string) bool {
	if modeNames[mode] == "" {
		return false
	}
	h.ctl.mu.Lock()
	if by == "terminal" {
		h.ctl.maximum = mode
	} else if !allowedMode(mode, h.ctl.maximum) {
		h.ctl.mu.Unlock()
		return false
	}
	h.ctl.mode = mode
	h.ctl.mu.Unlock()
	h.persistMode()
	h.ui.print(cDim + "⏺ " + L("Permissions (") + by + "): " + modeNames[mode] + cReset)
	h.publishSettings()
	return true
}

// openAsk shows a question and returns it; the same open question asked
// again (e.g. a plan resent after a timeout) is reused, not duplicated.
func (h *host) openAsk(kind, title, text string, options []string) *ask {
	h.ctl.mu.Lock()
	for _, a := range h.ctl.asks {
		if a.kind == kind && a.title == title && a.text == text {
			h.ctl.mu.Unlock()
			return a
		}
	}
	a := &ask{id: proto.RandHex(6), kind: kind, title: title, text: text, options: options, ch: make(chan decision, 1)}
	h.ctl.asks = append(h.ctl.asks, a)
	h.ctl.mu.Unlock()

	var hint string
	switch kind {
	case "approval":
		hint = "[y] allow · [n] deny (add a reason after it) · [a] allow and switch to full access"
	case "plan":
		hint = "[y] approve · anything else: reject with that as feedback"
	default:
		if len(options) > 0 {
			var opts []string
			for i, o := range options {
				opts = append(opts, fmt.Sprintf("[%d] %s", i+1, o))
			}
			hint = strings.Join(opts, " · ") + " (or type an answer)"
		} else {
			hint = "[y] yes · [n] no (or type an answer)"
		}
	}
	body := ""
	if kind == "plan" || kind == "confirm" {
		body = "\n" + answerMD(text)
	} else if strings.TrimSpace(text) != "" {
		body = "\n" + strings.Join(preview(text, "    ", 8), "\n")
	}
	h.ui.print(cYellow + "⏺ " + cBold + title + cReset + body + "\n" + cDim + "  ⎿  " + hint + L(" — or answer in the web console") + cReset)
	h.post(map[string]any{"kind": "ask", "ask_id": a.id, "ask_kind": kind, "title": title, "text": text, "options": options})
	return a
}

func answerMD(text string) string { return answer(text) }

// resolve closes an open ask with the user's answer.
func (h *host) resolve(id string, ans decision) bool {
	h.ctl.mu.Lock()
	var a *ask
	for i, x := range h.ctl.asks {
		if x.id == id {
			a = x
			h.ctl.asks = append(h.ctl.asks[:i], h.ctl.asks[i+1:]...)
			break
		}
	}
	h.ctl.mu.Unlock()
	if a == nil {
		return false
	}
	a.ch <- ans
	msg := ans.Decision
	if ans.Text != "" {
		msg += ": " + ans.Text
	}
	h.ui.print(cDim + "  ⎿  " + msg + " (" + ans.By + ")" + cReset)
	h.post(map[string]any{"kind": "answer", "ask_id": id, "decision": ans.Decision, "text": ans.Text, "by": ans.By})
	return true
}

// await blocks until the ask is answered or d passes (ok false: still open).
func (h *host) await(a *ask, d time.Duration) (decision, bool) {
	h.ui.setTool("Waiting for your answer")
	defer h.ui.setTool("")
	select {
	case ans := <-a.ch:
		return ans, true
	case <-time.After(d):
		return decision{}, false
	}
}

var yesRe = regexp.MustCompile(`(?i)^(y|yes|ok|是|好|允许|同意|批准|可以)$`)
var noRe = regexp.MustCompile(`(?i)^(n|no|否|不|拒绝|不行)\b\s*[:：,，]?\s*`)

// parseTerminalAnswer turns a typed line into an answer for the ask.
func parseTerminalAnswer(a *ask, msg string) decision {
	m := strings.TrimSpace(msg)
	ans := decision{By: "terminal"}
	switch a.kind {
	case "approval":
		switch {
		case yesRe.MatchString(m):
			ans.Decision = "allow"
		case strings.EqualFold(m, "a") || strings.EqualFold(m, "always"):
			ans.Decision = "always"
		default:
			ans.Decision, ans.Text = "deny", strings.TrimSpace(noRe.ReplaceAllString(m, ""))
		}
	case "plan":
		if yesRe.MatchString(m) {
			ans.Decision = "approve"
		} else {
			ans.Decision, ans.Text = "reject", strings.TrimSpace(noRe.ReplaceAllString(m, ""))
		}
	default:
		ans.Decision = m
		for i, o := range a.options {
			if m == fmt.Sprint(i+1) || strings.EqualFold(m, o) {
				ans.Decision = o
			}
		}
		if len(a.options) == 0 {
			if yesRe.MatchString(m) {
				ans.Decision = "yes"
			} else if noRe.MatchString(m) && strings.TrimSpace(noRe.ReplaceAllString(m, "")) == "" {
				ans.Decision = "no"
			}
		}
	}
	return ans
}

// onSubmit handles typed lines that are not for the agent: answers to an
// open ask and /commands. Called with the UI lock held: no direct printing.
func (h *host) onSubmit(msg string) bool {
	if cmd, arg, _ := strings.Cut(strings.TrimSpace(msg), " "); cmd == "/mode" || cmd == "/auto" || cmd == "/full" || cmd == "/settings" {
		arg = strings.TrimSpace(arg)
		if cmd != "/mode" {
			arg = legacyCommand(cmd, arg, h.mode())
		}
		go func() {
			if modeNames[arg] == "" {
				h.ui.print(cDim + "⏺ Permissions: " + modeNames[h.mode()] + " · usage: /mode plan|ask|edits|full" + cReset)
				return
			}
			h.setMode(arg, "terminal")
		}()
		return true
	}
	if text, ok := strings.CutPrefix(strings.TrimSpace(msg), "/feedback"); ok {
		go func() {
			text = strings.TrimSpace(text)
			if text == "" {
				h.ui.print(cDim + "⏺ " + L("usage: /feedback <your request or problem>") + cReset)
				return
			}
			body, _ := json.Marshal(map[string]string{"content": text})
			req, _ := http.NewRequest("POST", h.relay+"/v1/host/feedback", bytes.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+h.token)
			_ = signDevice(req, body)
			req.Header.Set("Content-Type", "application/json")
			if r, err := h.http.Do(req); err == nil && r.StatusCode < 300 {
				r.Body.Close()
				h.ui.print(cGreen + "⏺ " + cReset + L("Thanks, feedback sent. You can follow its status under Feedback in the web console."))
			} else {
				h.ui.print(cYellow + "⏺ " + cReset + L("Feedback could not be sent, please try again later."))
			}
		}()
		return true
	}
	h.ctl.mu.Lock()
	var a *ask
	if len(h.ctl.asks) > 0 {
		a = h.ctl.asks[0]
	}
	h.ctl.mu.Unlock()
	if a != nil {
		go h.resolve(a.id, parseTerminalAnswer(a, msg))
		return true
	}
	go h.event("terminal", msg)
	return false
}

// ---- permission checks ----

// inside reports whether p (absolute) is within the session directory.
func (h *host) inside(p string) bool {
	dir, err := filepath.EvalSymlinks(h.dir)
	if err != nil || !withinRoot(filepath.Clean(h.dir), filepath.Clean(p)) {
		return false
	}
	real, err := resolvedPath(p)
	return err == nil && withinRoot(dir, real)
}

// permit decides whether the agent may run pr under the permission mode,
// asking the user when needed. It returns a refusal message, or "" to go ahead.
func (h *host) permit(pr *proto.Request) string {
	mode := h.mode()
	needs := false
	switch pr.Op {
	case proto.OpWrite, proto.OpEdit:
		switch mode {
		case "plan":
			return "[DENIED] plan mode: no changes yet. Investigate read-only, then present your plan with dwb plan; editing requires local permission."
		case "ask":
			needs = true
		case "edits":
			for _, p := range pr.Args {
				if pr.Op == proto.OpEdit && p == "-all" {
					continue
				}
				if !h.inside(h.abs(p)) {
					needs = true
				}
			}
		}
	case proto.OpBash:
		if mode == "plan" {
			return "[DENIED] plan mode: commands disabled"
		}
		needs = mode != "full"
	default: // reads and everything else
		return ""
	}
	if !needs {
		return ""
	}
	arg := strings.Join(pr.Args, " ")
	title := map[string]string{proto.OpWrite: "Write(" + arg + ")", proto.OpEdit: "Update(" + arg + ")"}[pr.Op]
	if pr.Op == proto.OpBash {
		title = "Bash(" + firstLine(pr.Stdin) + ")"
	}
	a := h.openAsk("approval", "Allow "+title+"?", pr.Stdin, nil)
	d := time.Duration(max(pr.Timeout-15, 30)) * time.Second
	ans, ok := h.await(a, min(d, 5*time.Minute))
	if !ok {
		h.resolve(a.id, decision{Decision: "deny", Text: "no answer in time", By: "timeout"})
		return "[DENIED] the user did not answer the approval in time; tell them what you need and wait."
	}
	switch ans.Decision {
	case "always":
		h.setMode("full", ans.By)
		return ""
	case "allow":
		return ""
	}
	msg := "[DENIED] the user did not allow this " + pr.Op + "."
	if ans.Text != "" {
		msg += " Their reason: " + strings.TrimRight(ans.Text, "。.") + "."
	}
	return msg + " Do not retry it as is; adjust or ask them."
}

// ---- plan / confirm from the agent ----

func (h *host) plan(pr *proto.Request) string {
	a := h.openAsk("plan", "Plan for approval", pr.Stdin, nil)
	ans, ok := h.await(a, time.Duration(max(pr.Timeout-15, 30))*time.Second)
	if !ok {
		return "[NO DECISION YET] the user has not decided; run the same dwb plan again to keep waiting."
	}
	if ans.Decision == "approve" {
		if h.mode() == "plan" {
			if !h.setMode("edits", ans.By) {
				return "[PLAN APPROVED] The local permission limit still requires read-only operation."
			}
		}
		if ans.Text != "" {
			return "[PLAN APPROVED] with a note: " + ans.Text
		}
		return "[PLAN APPROVED] go ahead."
	}
	return "[PLAN REJECTED] feedback: " + ans.Text + "\nRevise the plan and present it again with dwb plan, or ask with dwb wait."
}

func (h *host) confirm(pr *proto.Request) string {
	var options []string
	var words []string
	for i := 0; i < len(pr.Args); i++ {
		if pr.Args[i] == "-options" && i+1 < len(pr.Args) {
			for _, o := range strings.Split(pr.Args[i+1], "|") {
				if o = strings.TrimSpace(o); o != "" {
					options = append(options, o)
				}
			}
			i++
			continue
		}
		words = append(words, pr.Args[i])
	}
	q := strings.TrimSpace(strings.Join(words, " ") + "\n" + pr.Stdin)
	a := h.openAsk("confirm", "Question", q, options)
	ans, ok := h.await(a, time.Duration(max(pr.Timeout-15, 30))*time.Second)
	if !ok {
		return "[NO DECISION YET] the user has not answered; run the same dwb confirm again to keep waiting."
	}
	out := "[ANSWER] " + ans.Decision
	if ans.Text != "" {
		out += "\n" + ans.Text
	}
	return out
}

// ---- requests from the web console ----

// webAnswer: Args [ask_id, decision], Stdin optional text.
func (h *host) webAnswer(pr *proto.Request) {
	if len(pr.Args) >= 2 {
		h.resolve(pr.Args[0], decision{Decision: pr.Args[1], Text: pr.Stdin, By: "web"})
	}
}

func legacyMode(auto, full bool) string {
	if full {
		return "full"
	}
	if auto {
		return "edits"
	}
	return defaultMode
}

// Parse all settings before applying any of them. Never use a legacy flag
// to recover from an invalid explicit mode.
func settingsMode(args []string) string {
	var auto, full, legacy bool
	var mode string
	for _, kv := range args {
		k, v, _ := strings.Cut(kv, "=")
		switch k {
		case "mode":
			if mode != "" || modeNames[v] == "" {
				return ""
			}
			mode = v
		case "auto", "full":
			legacy = true
			var enabled bool
			switch strings.ToLower(v) {
			case "1", "true", "on":
				enabled = true
			case "0", "false", "off":
			default:
				return ""
			}
			if k == "auto" {
				auto = enabled
			} else {
				full = enabled
			}
		}
	}
	if mode != "" || !legacy {
		return mode
	}
	return legacyMode(auto, full)
}

func legacyCommand(cmd, arg, current string) string {
	if cmd == "/settings" {
		if modeNames[arg] != "" {
			return arg
		}
		return settingsMode(strings.Fields(arg))
	}
	key := strings.TrimPrefix(cmd, "/")
	if arg == "" { // bare commands toggle the corresponding permission
		if current == legacyMode(key == "auto", key == "full") {
			return defaultMode
		}
		arg = "on"
	}
	return settingsMode([]string{key + "=" + arg})
}

func (h *host) webSettings(pr *proto.Request) bool {
	return h.setMode(settingsMode(pr.Args), "web")
}

var unsafeName = regexp.MustCompile(`[^\p{L}\p{N}._-]+`)

// saveUploads stores files attached in the web console under the session
// directory and returns lines telling the agent where they are.
func (h *host) saveUploads(files []proto.File) []string {
	lines, err := h.saveUploadsDurable(files)
	if err != nil {
		return []string{"[attachments could not be saved: " + err.Error() + "]"}
	}
	return lines
}
