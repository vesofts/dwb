package main

// Terminal UI in the spirit of Claude Code: a scrolling activity log above a
// live prompt area (spinner status line + input line). Agent operations show
// as "⏺ Tool(arg)" with a dim "⎿ summary", answers are rendered Markdown.
// Only the standard library is used: the terminal is switched to
// non-canonical, no-echo mode with stty and the input line is edited by hand.
// When stdin is not a terminal the UI degrades to plain line-based I/O.

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	cReset  = "\033[0m"
	cBold   = "\033[1m"
	cDim    = "\033[2m"
	cRed    = "\033[31m"
	cGreen  = "\033[32m"
	cYellow = "\033[33m"
	cBlue   = "\033[34m"
	cCyan   = "\033[36m"
	cOrange = "\033[38;5;209m"
	cUserBg = "\033[48;5;236m"
)

var spinFrames = []string{"·", "✢", "✳", "✶", "✻", "✽", "✻", "✶", "✳", "✢"}

type ui struct {
	tty   bool
	input chan string
	quit  func() // detach: the session stays resumable
	end   func() // end the session for good (/end)

	// onSubmit sees every typed message first; true means it was consumed
	// (an answer to an approval, a /command) and must not reach the agent.
	onSubmit func(msg string) bool
	headless bool // no terminal input: started by the daemon, driven from the web console

	mu        sync.Mutex
	buf       []rune
	cursor    int // insert position in buf
	curRow    int // terminal row of the cursor, counted from the top of the prompt area
	paste     bool
	width     int
	drawn     int // lines occupied by the prompt area
	connected bool
	waiting   bool // agent is waiting for the user's message
	busySince time.Time
	tool      string // current operation shown in the status line
	frame     int
	lastCtrlC time.Time
	sttySaved string
}

func newUI(input chan string, quit, end func()) *ui {
	u := &ui{input: input, quit: quit, end: end, width: 80}
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&os.ModeCharDevice != 0 {
		if fo, err := os.Stdout.Stat(); err == nil && fo.Mode()&os.ModeCharDevice != 0 {
			u.tty = true
		}
	}
	return u
}

func (u *ui) start() {
	if u.headless {
		return
	}
	if !u.tty {
		go u.plainInput()
		return
	}
	if out, err := u.stty("-g"); err == nil {
		u.sttySaved = strings.TrimSpace(out)
	}
	_, _ = u.stty("-icanon", "-echo", "-isig", "min", "1")
	fmt.Print("\033[?2004h") // bracketed paste
	u.readWidth()
	winch := make(chan os.Signal, 1)
	notifyResize(winch)
	go func() {
		for range winch {
			u.mu.Lock()
			u.readWidth()
			u.redrawLocked()
			u.mu.Unlock()
		}
	}()
	go u.keyLoop()
	go func() {
		for range time.Tick(120 * time.Millisecond) {
			u.mu.Lock()
			if u.connected && !u.waiting {
				u.frame++
				u.redrawLocked()
			}
			u.mu.Unlock()
		}
	}()
	u.mu.Lock()
	u.redrawLocked()
	u.mu.Unlock()
}

func (u *ui) restore() {
	if !u.tty {
		return
	}
	u.mu.Lock()
	u.clearLocked()
	u.mu.Unlock()
	fmt.Print("\033[?2004l")
	if u.sttySaved != "" {
		_, _ = u.stty(u.sttySaved)
	} else {
		_, _ = u.stty("sane")
	}
}

func (u *ui) stty(args ...string) (string, error) {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	return string(out), err
}

func (u *ui) readWidth() {
	if out, err := u.stty("size"); err == nil {
		if f := strings.Fields(out); len(f) == 2 {
			if w, err := strconv.Atoi(f[1]); err == nil && w > 10 {
				u.width = w
			}
		}
	}
}

// ---- state changes from the host ----

func (u *ui) setConnected() {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.connected {
		u.connected = true
		u.busySince = time.Now()
		u.printLocked(cGreen + "⏺ " + cReset + "Agent connected" + cReset)
	}
}

// markJoined is used when resuming a session the agent already joined: the
// agent may be idle or between calls, so show it as connected and idle.
func (u *ui) markJoined() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.connected, u.waiting = true, true
	u.redrawLocked()
}

func (u *ui) setWaiting(w bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !w && !u.waiting && u.tool == "" {
		return // already busy: keep the elapsed timer running
	}
	if !w && u.waiting {
		u.busySince = time.Now()
	}
	u.waiting = w
	u.tool = ""
	u.redrawLocked()
}

func (u *ui) setTool(t string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.tool = t
	u.redrawLocked()
}

// print writes text into the log above the prompt area.
func (u *ui) print(s string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.printLocked(s)
}

func (u *ui) printLocked(s string) {
	if !u.tty {
		fmt.Println(stripANSI(s))
		return
	}
	u.clearLocked()
	fmt.Print(strings.ReplaceAll(s, "\n", "\r\n") + "\r\n")
	u.redrawLocked()
}

// activity logs one agent operation: "⏺ Title(arg)" plus dim detail lines.
func (u *ui) activity(title, arg string, detail []string, failed bool) {
	dot := cGreen + "⏺" + cReset
	if failed {
		dot = cRed + "⏺" + cReset
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s%s%s", dot, cBold, title, cReset)
	if arg != "" {
		fmt.Fprintf(&b, "(%s)", truncate(arg, u.width-len(title)-6))
	}
	for i, d := range detail {
		prefix := "     "
		if i == 0 {
			prefix = "  ⎿  "
		}
		b.WriteString("\n" + cDim + prefix + cReset + truncateANSI(d, u.width-6))
	}
	u.print(b.String())
}

// ---- prompt area ----

func (u *ui) clearLocked() {
	if !u.tty || u.drawn == 0 {
		return
	}
	fmt.Print("\r")
	if u.curRow > 0 {
		fmt.Printf("\033[%dA", u.curRow)
	}
	fmt.Print("\033[J")
	u.drawn, u.curRow = 0, 0
}

// promptPos returns the row (relative to the first input line) and column the
// cursor has after the prompt and the first n runes of the buffer, following
// the terminal's wrapping.
func (u *ui) promptPos(n int) (row, col int) {
	col = 2 // "> "
	for _, r := range u.buf[:n] {
		if r == '\n' {
			row, col = row+1, 2
			continue
		}
		w := runeWidth(r)
		if col+w > u.width {
			row, col = row+1, 0
		}
		col += w
	}
	return row, col
}

func (u *ui) moveWordLeft() {
	for u.cursor > 0 && u.buf[u.cursor-1] == ' ' {
		u.cursor--
	}
	for u.cursor > 0 && u.buf[u.cursor-1] != ' ' && u.buf[u.cursor-1] != '\n' {
		u.cursor--
	}
}

func (u *ui) moveWordRight() {
	for u.cursor < len(u.buf) && u.buf[u.cursor] == ' ' {
		u.cursor++
	}
	for u.cursor < len(u.buf) && u.buf[u.cursor] != ' ' && u.buf[u.cursor] != '\n' {
		u.cursor++
	}
}

func (u *ui) deleteRange(from, to int) {
	u.buf = append(u.buf[:from], u.buf[to:]...)
	u.cursor = from
}

func (u *ui) redrawLocked() {
	if !u.tty {
		return
	}
	u.clearLocked()
	var status string
	switch {
	case !u.connected:
		status = cDim + "Waiting for the agent to join…" + cReset
	case u.waiting:
		status = cDim + "Agent is waiting for you · \\ + enter for a new line · ctrl+c twice to detach · /end to end" + cReset
	default:
		secs := int(time.Since(u.busySince).Seconds())
		what := "Working…"
		if u.tool != "" {
			what = u.tool
		}
		status = fmt.Sprintf("%s%s %s%s %s(%ds · type to steer · ctrl+c to interrupt)%s",
			cOrange, spinFrames[u.frame%len(spinFrames)], truncate(what, u.width-45), cReset, cDim, secs, cReset)
	}
	status = truncateANSI(status, u.width-1)
	text := "> " + strings.ReplaceAll(string(u.buf), "\n", "\n  ")
	fmt.Print("\r\n" + status + "\r\n" + strings.ReplaceAll(text, "\n", "\r\n"))
	// blank line + status line + the wrapped input lines; the cursor ends on
	// the last one, so clearLocked moves up drawn-1 lines.
	u.drawn = 2
	for _, line := range strings.Split(text, "\n") {
		u.drawn += max(1, (displayWidth(line)+u.width-1)/u.width)
	}
	// the cursor is now at the end of the text; move it to the insert position
	endRow, _ := u.promptPos(len(u.buf))
	row, col := u.promptPos(u.cursor)
	if up := endRow - row; up > 0 {
		fmt.Printf("\033[%dA", up)
	}
	fmt.Printf("\r\033[%dC", col)
	u.curRow = u.drawn - 1 - (endRow - row)
}

// ---- input ----

func (u *ui) submitLocked() {
	msg := strings.TrimSpace(string(u.buf))
	u.buf, u.cursor = nil, 0
	if msg == "" {
		u.redrawLocked()
		return
	}
	if msg == "/end" {
		go u.end()
		return
	}
	u.clearLocked()
	for i, line := range strings.Split(msg, "\n") {
		p := "> "
		if i > 0 {
			p = "  "
		}
		fmt.Print(cUserBg + p + line + " " + cReset + "\r\n")
	}
	consumed := u.onSubmit != nil && u.onSubmit(msg)
	if !consumed && !u.waiting && u.connected {
		fmt.Print(cDim + "  ⎿  " + L("sent to the agent as a steer") + cReset + "\r\n")
	}
	u.redrawLocked()
	if consumed {
		return
	}
	select {
	case u.input <- msg:
	default:
	}
}

func (u *ui) keyLoop() {
	r := bufio.NewReader(os.Stdin)
	for {
		c, _, err := r.ReadRune()
		if err != nil {
			u.quit()
			return
		}
		u.mu.Lock()
		switch {
		case c == 0x1b:
			u.escapeLocked(r)
		case c == '\r' || c == '\n':
			if u.paste {
				u.insert('\n')
			} else if n := len(u.buf); n > 0 && u.cursor == n && u.buf[n-1] == '\\' {
				u.buf[n-1] = '\n'
			} else {
				u.submitLocked()
			}
		case c == 0x7f || c == 0x08: // backspace
			if u.cursor > 0 {
				u.deleteRange(u.cursor-1, u.cursor)
			}
		case c == 0x01: // ctrl+a
			u.cursor = 0
		case c == 0x05: // ctrl+e
			u.cursor = len(u.buf)
		case c == 0x02: // ctrl+b
			u.cursor = max(u.cursor-1, 0)
		case c == 0x06: // ctrl+f
			u.cursor = min(u.cursor+1, len(u.buf))
		case c == 0x0b: // ctrl+k: delete to end
			u.buf = u.buf[:u.cursor]
		case c == 0x15: // ctrl+u: delete to start
			u.deleteRange(0, u.cursor)
		case c == 0x17: // ctrl+w: delete previous word
			end := u.cursor
			u.moveWordLeft()
			u.deleteRange(u.cursor, end)
		case c == 0x03: // ctrl+c
			if u.ctrlCLocked() {
				u.mu.Unlock()
				u.quit()
				return
			}
		case c == 0x04: // ctrl+d
			if len(u.buf) == 0 {
				u.mu.Unlock()
				u.quit()
				return
			}
		case c == '\t' || c >= 0x20:
			u.insert(c)
		}
		u.redrawLocked()
		u.mu.Unlock()
	}
}

// ctrlCLocked clears the input, interrupts a busy agent, or (pressed twice
// while idle) asks to quit.
func (u *ui) ctrlCLocked() bool {
	switch {
	case len(u.buf) > 0:
		u.buf, u.cursor = nil, 0
	case u.connected && !u.waiting:
		u.clearLocked()
		fmt.Print(cYellow + "⏺ " + L("Interrupted") + cReset + cDim + L(" · told the agent to stop and wait") + cReset + "\r\n")
		select {
		case u.input <- "[the user pressed ctrl+c] Stop what you are doing now, report briefly with dwb wait, and wait for instructions.":
		default:
		}
	case time.Since(u.lastCtrlC) < 2*time.Second:
		return true
	default:
		u.lastCtrlC = time.Now()
		u.clearLocked()
		fmt.Print(cDim + L("Press ctrl+c again to detach (run dwb-host again to resume; /end ends the session)") + cReset + "\r\n")
	}
	return false
}

func (u *ui) insert(c rune) {
	u.buf = append(u.buf, 0)
	copy(u.buf[u.cursor+1:], u.buf[u.cursor:])
	u.buf[u.cursor] = c
	u.cursor++
}

// escapeLocked handles cursor keys and bracketed paste. Anything else is
// swallowed so stray escape sequences never end up in the input.
func (u *ui) escapeLocked(r *bufio.Reader) {
	c, _, err := r.ReadRune()
	if err != nil {
		return
	}
	switch c {
	case '\r', '\n': // alt/option+enter, or shift+enter mapped to ESC CR: new line
		u.insert('\n')
		return
	case 'b': // alt+b
		u.moveWordLeft()
		return
	case 'f': // alt+f
		u.moveWordRight()
		return
	case 'O': // application mode: ESC O H / ESC O F
		if k, _, err := r.ReadRune(); err == nil {
			switch k {
			case 'H':
				u.cursor = 0
			case 'F':
				u.cursor = len(u.buf)
			case 'D':
				u.cursor = max(u.cursor-1, 0)
			case 'C':
				u.cursor = min(u.cursor+1, len(u.buf))
			}
		}
		return
	case '[':
	default:
		return
	}
	var seq []rune
	for {
		c, _, err := r.ReadRune()
		if err != nil {
			return
		}
		seq = append(seq, c)
		if c >= 0x40 && c <= 0x7e {
			break
		}
	}
	switch string(seq) {
	case "13;2u", "27;2;13~", "13;3u", "27;3;13~": // shift/alt+enter (CSI u, xterm modifyOtherKeys)
		u.insert('\n')
	case "200~":
		u.paste = true
	case "201~":
		u.paste = false
	case "D":
		u.cursor = max(u.cursor-1, 0)
	case "C":
		u.cursor = min(u.cursor+1, len(u.buf))
	case "H", "1~", "7~":
		u.cursor = 0
	case "F", "4~", "8~":
		u.cursor = len(u.buf)
	case "3~": // delete
		if u.cursor < len(u.buf) {
			u.deleteRange(u.cursor, u.cursor+1)
		}
	case "1;5D", "1;3D": // ctrl/alt + left
		u.moveWordLeft()
	case "1;5C", "1;3C": // ctrl/alt + right
		u.moveWordRight()
	}
}

func (u *ui) plainInput() {
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var buf []string
	for sc.Scan() {
		line := sc.Text()
		if strings.HasSuffix(line, `\`) {
			buf = append(buf, strings.TrimSuffix(line, `\`))
			continue
		}
		buf = append(buf, line)
		msg := strings.TrimSpace(strings.Join(buf, "\n"))
		buf = nil
		if msg == "/end" {
			u.end()
		}
		if msg != "" && (u.onSubmit == nil || !u.onSubmit(msg)) {
			u.input <- msg
		}
	}
	u.quit()
}

// ---- rendering helpers ----

var (
	ansiRe   = regexp.MustCompile(`\x1b\[[0-9;?]*[a-zA-Z]`)
	boldRe   = regexp.MustCompile(`\*\*([^*]+)\*\*`)
	codeRe   = regexp.MustCompile("`([^`]+)`")
	headRe   = regexp.MustCompile(`^(#{1,6})\s+(.*)$`)
	bulletRe = regexp.MustCompile(`^(\s*)[-*]\s+(.*)$`)
)

func stripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

// renderMarkdown turns the agent's Markdown answer into terminal styling.
func renderMarkdown(md string) string {
	var out []string
	inCode := false
	for _, line := range strings.Split(strings.TrimRight(md, "\n"), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "```") {
			inCode = !inCode
			continue
		}
		if inCode {
			out = append(out, "  "+cCyan+line+cReset)
			continue
		}
		if m := headRe.FindStringSubmatch(line); m != nil {
			out = append(out, cBold+inline(m[2])+cReset)
			continue
		}
		if m := bulletRe.FindStringSubmatch(line); m != nil {
			line = m[1] + "• " + m[2]
		}
		out = append(out, inline(line))
	}
	return strings.Join(out, "\n")
}

func inline(s string) string {
	s = codeRe.ReplaceAllString(s, cBlue+"$1"+cReset)
	return boldRe.ReplaceAllString(s, cBold+"$1"+cReset)
}

// answer formats an agent message the way Claude Code shows assistant text.
func answer(md string) string {
	lines := strings.Split(renderMarkdown(md), "\n")
	for i := range lines {
		if i == 0 {
			lines[i] = "⏺ " + lines[i]
		} else {
			lines[i] = "  " + lines[i]
		}
	}
	return strings.Join(lines, "\n")
}

func runeWidth(r rune) int {
	switch {
	case r == '\t':
		return 4
	case r < 0x1100:
		return 1
	case r >= 0x1100 && r <= 0x115f, r >= 0x2e80 && r <= 0xa4cf, r >= 0xac00 && r <= 0xd7a3,
		r >= 0xf900 && r <= 0xfaff, r >= 0xfe30 && r <= 0xfe4f, r >= 0xff00 && r <= 0xff60,
		r >= 0xffe0 && r <= 0xffe6, r >= 0x1f300 && r <= 0x1faff, r >= 0x20000 && r <= 0x3fffd:
		return 2
	}
	return 1
}

func displayWidth(s string) int {
	w := 0
	for _, r := range stripANSI(s) {
		w += runeWidth(r)
	}
	return w
}

func truncate(s string, max int) string {
	s = strings.ReplaceAll(s, "\n", " ⏎ ")
	if max < 4 {
		max = 4
	}
	w := 0
	for i, r := range s {
		w += runeWidth(r)
		if w > max-1 {
			return s[:i] + "…"
		}
	}
	return s
}

// truncateANSI shortens a styled line by visible width, keeping it closed.
func truncateANSI(s string, max int) string {
	if displayWidth(s) <= max {
		return s
	}
	return truncate(stripANSI(s), max)
}
