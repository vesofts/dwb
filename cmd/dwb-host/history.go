package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Local session history: dwb-host pulls its own session's transcript from
// the relay (GET /v1/host/history, host token + device proof) into
//
//	~/.dwb/sessions/<relay-hash>/<code>/events.jsonl  one event per line, by seq
//	                                    state.json    last seq, gaps
//	                                    handoff.md    recent conversation for a new agent
//
// relay-hash is the first 16 hex of sha256(relay URL without trailing "/"),
// so sessions of different relays never mix. Directories are 0700, files
// 0600. The token is never written here.

const (
	historyInterval   = 15 * time.Second
	historyMaxBackoff = 5 * time.Minute
	historyPage       = 500
	historyFinalWait  = 5 * time.Second
	historyFinalGrace = 500 * time.Millisecond // after a final sync timed out
	handoffEvents     = 80                     // events shown in handoff.md
	handoffText       = 1500                   // bytes per event text in handoff.md
)

func sessionsRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".dwb", "sessions")
}

func relayHash(relay string) string {
	sum := sha256.Sum256([]byte(strings.TrimRight(relay, "/")))
	return hex.EncodeToString(sum[:8])
}

// safeCode keeps a relay-issued code as is; anything else becomes a hash so
// it cannot leave the sessions directory.
func safeCode(code string) string {
	ok := code != ""
	for _, c := range code {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			ok = false
		}
	}
	if ok {
		return code
	}
	sum := sha256.Sum256([]byte(code))
	return "x-" + hex.EncodeToString(sum[:8])
}

func sessionHistoryDir(relay, code string) string {
	return filepath.Join(sessionsRoot(), relayHash(relay), safeCode(code))
}

// handoffPath is the absolute path announced in dwb context.
func handoffPath(relay, code string) string {
	return filepath.Join(sessionHistoryDir(relay, code), "handoff.md")
}

type historyState struct {
	Relay   string     `json:"relay"`
	Code    string     `json:"code"`
	LastSeq int64      `json:"last_seq"`
	Gaps    [][2]int64 `json:"gaps,omitempty"` // seq ranges the relay no longer had
	Synced  time.Time  `json:"synced"`
	Repairs int        `json:"repairs,omitempty"` // partial trailing lines cut from events.jsonl
}

type historySync struct {
	relay, code, token string
	http               *http.Client
	dir                string
	st                 historyState
	kick               chan struct{}
	mu                 sync.Mutex // one sync at a time in this process
	lockF              *os.File   // open dir/.lock holding the OS lock
	dirty              bool       // handoff.md is behind events.jsonl
	cancel             context.CancelFunc
	done               chan struct{} // closed when run returns
	warn               func(string)
	secrets            []string // known secrets (account key) masked besides the host token

	stMu    sync.Mutex // sync status, read by dwb context
	lastOK  time.Time
	lastErr string
	failing bool
}

func newHistorySync(relay, code, token string, c *http.Client) *historySync {
	relay = strings.TrimRight(relay, "/")
	hs := &historySync{relay: relay, code: code, token: token, http: c, dir: sessionHistoryDir(relay, code), kick: make(chan struct{}, 1)}
	hs.st = historyState{Relay: relay, Code: code}
	if data, err := os.ReadFile(filepath.Join(hs.dir, "state.json")); err == nil {
		var st historyState
		if json.Unmarshal(data, &st) == nil && st.Code == code {
			hs.st = st
		}
	}
	hs.syncLastSeq()
	hs.dirty = true // a crash may have left handoff.md behind the log: rebuild once
	return hs
}

func (hs *historySync) handoff() string { return filepath.Join(hs.dir, "handoff.md") }

// ensureDirs creates ~/.dwb/sessions/<hash>/<code> and tightens each level.
func (hs *historySync) ensureDirs() error {
	if err := os.MkdirAll(hs.dir, 0o700); err != nil {
		return err
	}
	root := filepath.Dir(sessionsRoot())
	for d := hs.dir; ; d = filepath.Dir(d) {
		_ = os.Chmod(d, 0o700)
		if d == root || d == filepath.Dir(d) {
			return nil
		}
	}
}

type historyPageResp struct {
	Code   string            `json:"code"`
	First  int64             `json:"first"`
	Last   int64             `json:"last"`
	More   bool              `json:"more"`
	Events []json.RawMessage `json:"events"`
}

// errHistoryLocked: another dwb-host process syncs this session directory.
var errHistoryLocked = errors.New("another dwb-host")

// lock takes an OS lock (flock / LockFileEx) on dir/.lock for the life of
// this process, so two dwb-hosts never append to the same events.jsonl. The
// OS drops it when the process dies; the file itself is never removed, so
// there is no stale-file takeover to race on.
func (hs *historySync) lock() error {
	if hs.lockF != nil {
		return nil
	}
	p := filepath.Join(hs.dir, ".lock")
	f, err := os.OpenFile(p, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	busy, err := tryLockFile(f)
	if busy || err != nil {
		f.Close()
		if busy {
			return fmt.Errorf("%w is already saving history of session %s to %s; this one does not", errHistoryLocked, hs.code, hs.dir)
		}
		return fmt.Errorf("history: lock %s: %v", p, err)
	}
	_ = f.Chmod(0o600)
	hs.lockF = f
	return nil
}

// release drops the lock (closing the file releases it).
func (hs *historySync) release() {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if hs.lockF != nil {
		hs.lockF.Close()
		hs.lockF = nil
	}
}

// repairTail cuts a partial last line (a write cut short by a crash or a
// full disk) so the next append starts on a fresh line; it is counted in
// state and shown in handoff.md, never dropped silently.
func (hs *historySync) repairTail() error {
	p := filepath.Join(hs.dir, "events.jsonl")
	data, err := os.ReadFile(p)
	if err != nil || len(data) == 0 || data[len(data)-1] == '\n' {
		return nil
	}
	if err := os.Truncate(p, int64(bytes.LastIndexByte(data, '\n')+1)); err != nil {
		return fmt.Errorf("history: cannot repair %s: %v", p, err)
	}
	hs.st.Repairs++
	return nil
}

// syncLastSeq makes the log the truth for progress: what it holds is never
// refetched, what it lost (cut tail, deleted file) is fetched again.
func (hs *historySync) syncLastSeq() {
	if _, err := os.Stat(filepath.Join(hs.dir, "events.jsonl")); err != nil {
		hs.st.LastSeq = 0
		return
	}
	evs, _, _ := hs.tailEvents(1)
	hs.st.LastSeq = 0
	if len(evs) == 1 {
		hs.st.LastSeq = evs[0].Seq
	}
}

func (hs *historySync) syncOnce() error { return hs.syncCtx(context.Background()) }

// syncCtx fetches every event after the last stored seq, appends new ones
// (seq strictly increasing: duplicates are dropped) and records gaps. State
// and handoff.md are written for whatever was appended even when a later
// page fails; the next call resumes after the last written event.
func (hs *historySync) syncCtx(ctx context.Context) (err error) {
	hs.mu.Lock()
	defer hs.mu.Unlock()
	if err := hs.ensureDirs(); err != nil {
		return err
	}
	if err := hs.lock(); err != nil {
		return err
	}
	repairs := hs.st.Repairs
	if err := hs.repairTail(); err != nil {
		return err
	}
	hs.syncLastSeq()
	if hs.st.Repairs != repairs {
		hs.dirty = true
	}
	defer func() {
		hs.st.Synced = time.Now().UTC()
		if e := writePrivate(filepath.Join(hs.dir, "state.json"), mustJSON(hs.st)); e != nil && err == nil {
			err = e
		}
		if _, statErr := os.Stat(hs.handoff()); hs.dirty || statErr != nil {
			if e := writePrivate(hs.handoff(), []byte(hs.renderHandoff())); e != nil {
				hs.dirty = true // retried next sync
				if err == nil {
					err = e
				}
			} else {
				hs.dirty = false
			}
		}
	}()
	for page := 0; page < 100; page++ {
		u := fmt.Sprintf("%s/v1/host/history?after=%d&limit=%d", hs.relay, hs.st.LastSeq, historyPage)
		req, _ := http.NewRequestWithContext(ctx, "GET", u, nil)
		req.Header.Set("Authorization", "Bearer "+hs.token)
		_ = signDevice(req, nil)
		resp, err := hs.http.Do(req)
		if err != nil {
			return err
		}
		var pr historyPageResp
		err = nil
		if resp.StatusCode != http.StatusOK {
			msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			err = fmt.Errorf("history: %s %s", resp.Status, bytes.TrimSpace(msg))
		} else if e := json.NewDecoder(io.LimitReader(resp.Body, 256<<20)).Decode(&pr); e != nil {
			err = fmt.Errorf("history: %v", e)
		}
		resp.Body.Close()
		if err != nil {
			return err
		}
		var lines [][]byte
		last := hs.st.LastSeq
		var gaps [][2]int64
		for _, raw := range pr.Events {
			var e struct{ Seq int64 }
			if json.Unmarshal(raw, &e) != nil || e.Seq <= last {
				continue // duplicate or replay
			}
			if e.Seq > last+1 {
				gaps = append(gaps, [2]int64{last + 1, e.Seq - 1})
			}
			var buf bytes.Buffer
			if json.Compact(&buf, raw) != nil {
				continue
			}
			lines = append(lines, append(hs.redact(buf.Bytes()), '\n'))
			last = e.Seq
		}
		if len(lines) > 0 {
			if err := appendPrivate(filepath.Join(hs.dir, "events.jsonl"), bytes.Join(lines, nil)); err != nil {
				_ = hs.repairTail() // a short write leaves a partial line: cut it now
				return err
			}
			hs.st.LastSeq = last
			hs.st.Gaps = append(hs.st.Gaps, gaps...)
			hs.dirty = true
		}
		if !pr.More || len(pr.Events) == 0 {
			break
		}
	}
	return nil
}

// start runs the background sync until final (or stop) cancels it.
func (hs *historySync) start() {
	ctx, cancel := context.WithCancel(context.Background())
	hs.cancel, hs.done = cancel, make(chan struct{})
	go func() {
		defer close(hs.done)
		hs.run(ctx)
	}()
}

// stop cancels the background sync (its request too) and waits up to d for
// it to return; false if it did not.
func (hs *historySync) stop(d time.Duration) bool {
	if hs.cancel == nil {
		return true
	}
	hs.cancel()
	select {
	case <-hs.done:
		return true
	case <-time.After(d):
		return false
	}
}

// final is the last sync before exit: it cancels the background sync first,
// then syncs once, all within d so a slow relay cannot hold the exit. The
// error says what may be missing; the lock is released when done.
func (hs *historySync) final(d time.Duration) error {
	deadline := time.Now().Add(d)
	if !hs.stop(d) {
		return fmt.Errorf("history: background sync did not stop within %v", d)
	}
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- hs.syncCtx(ctx) }()
	select {
	case err := <-done:
		hs.release()
		return err
	case <-ctx.Done():
		// the cancelled request returns at once; let the sync finish its own
		// state/handoff writes (atomic renames) and drop the lock, briefly, so
		// nothing keeps writing after final returns. A sync stuck elsewhere
		// (e.g. a hung disk) is left after historyFinalGrace: exit stays bounded.
		cancel()
		select {
		case <-done:
			hs.release()
		case <-time.After(historyFinalGrace):
		}
		return fmt.Errorf("history: final sync timed out after %v", d)
	}
}

func mustJSON(v any) []byte { b, _ := json.MarshalIndent(v, "", "  "); return b }

func appendPrivate(p string, data []byte) error {
	f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_ = f.Chmod(0o600)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

// writePrivate replaces p atomically with a 0600 file.
func writePrivate(p string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(p), "."+filepath.Base(p)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), p)
}

type histEvent struct {
	Seq    int64          `json:"seq"`
	T      time.Time      `json:"t"`
	Kind   string         `json:"kind"`
	Op     string         `json:"op"`
	Args   []string       `json:"args"`
	Say    string         `json:"say"`
	Text   string         `json:"text"`
	Exit   int            `json:"exit"`
	Source string         `json:"source"`
	Data   map[string]any `json:"data"`
}

// tailEvents returns the last n events of events.jsonl and how many there are.
func (hs *historySync) tailEvents(n int) ([]histEvent, int, int) {
	f, err := os.Open(filepath.Join(hs.dir, "events.jsonl"))
	if err != nil {
		return nil, 0, 0
	}
	defer f.Close()
	var ring []histEvent
	total, bad := 0, 0
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 64<<20)
	for sc.Scan() {
		var e histEvent
		if json.Unmarshal(sc.Bytes(), &e) != nil || e.Seq <= 0 {
			bad++
			continue
		}
		total++
		ring = append(ring, e)
		if len(ring) > n {
			ring = ring[1:]
		}
	}
	if sc.Err() != nil {
		bad++ // an over-long line stops the scan
	}
	return ring, total, bad
}

func clipText(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("\n… (%d bytes more in events.jsonl)", len(s)-n)
}

func (hs *historySync) renderHandoff() string {
	evs, total, bad := hs.tailEvents(handoffEvents)
	var b strings.Builder
	fmt.Fprintf(&b, "# dwb session %s: handoff\n\n", hs.code)
	host := hs.relay
	if u, err := url.Parse(hs.relay); err == nil && u.Host != "" {
		host = u.Host
	}
	fmt.Fprintf(&b, "Relay: %s · synced %s · last seq %d\n", host, hs.st.Synced.Format(time.RFC3339), hs.st.LastSeq)
	fmt.Fprintf(&b, "Local log: %s (events synced to this computer; the relay keeps only recent events and may shorten long texts, so older or cut parts can be missing: see GAP lines)\n\n", filepath.Join(hs.dir, "events.jsonl"))
	b.WriteString("> CAUTION: this transcript may contain secrets typed or printed in the session. Only known dwb tokens/keys and common token patterns are masked as [REDACTED]; other secrets are NOT detected. Keep this file private.\n\n")
	if bad > 0 {
		fmt.Fprintf(&b, "> WARNING: %d unreadable line(s) in events.jsonl were skipped.\n", bad)
	}
	if hs.st.Repairs > 0 {
		fmt.Fprintf(&b, "> WARNING: a partial last line of events.jsonl was cut %d time(s) (interrupted write); those events were fetched again.\n", hs.st.Repairs)
	}
	if len(evs) == 0 {
		b.WriteString("_No conversation yet._\n")
		return b.String()
	}
	if total > len(evs) {
		fmt.Fprintf(&b, "> Window: the last %d of %d stored events (seq %d–%d). Earlier ones are in events.jsonl.\n", len(evs), total, evs[0].Seq, evs[len(evs)-1].Seq)
	}
	for _, g := range hs.st.Gaps {
		fmt.Fprintf(&b, "> GAP: events seq %d–%d are missing (the relay no longer kept them when synced).\n", g[0], g[1])
	}
	b.WriteString("\n---\n\n")
	prev := evs[0].Seq - 1
	for _, e := range evs {
		if e.Seq > prev+1 {
			fmt.Fprintf(&b, "> [gap: seq %d–%d missing]\n\n", prev+1, e.Seq-1)
		}
		prev = e.Seq
		ts := ""
		if !e.T.IsZero() {
			ts = e.T.Local().Format("01-02 15:04")
		}
		switch e.Kind {
		case "user":
			src := e.Source
			if src == "" {
				src = "user"
			}
			fmt.Fprintf(&b, "**User** (%s, %s, #%d):\n%s\n\n", src, ts, e.Seq, clipText(e.Text, handoffText))
		case "call":
			fmt.Fprintf(&b, "**Agent → dwb %s** %s (#%d)", e.Op, strings.Join(e.Args, " "), e.Seq)
			if e.Say != "" {
				fmt.Fprintf(&b, " — %s", e.Say)
			}
			b.WriteString("\n")
			if t := strings.TrimSpace(e.Text); t != "" {
				fmt.Fprintf(&b, "%s\n", clipText(t, handoffText))
			}
			b.WriteString("\n")
		case "result":
			fmt.Fprintf(&b, "Result %s exit %d (#%d):\n```\n%s\n```\n\n", e.Op, e.Exit, e.Seq, clipText(e.Text, handoffText))
		case "system":
			fmt.Fprintf(&b, "_system (%s, #%d): %s_\n\n", ts, e.Seq, clipText(e.Text, 300))
		default:
			d, _ := json.Marshal(e.Data)
			fmt.Fprintf(&b, "_%s (#%d): %s_\n\n", e.Kind, e.Seq, clipText(string(d), 500))
		}
	}
	return b.String()
}

func nextBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return 5 * time.Second
	}
	return min(d*2, historyMaxBackoff)
}

// run syncs every historyInterval (or when kicked), backing off on errors.
func (hs *historySync) run(ctx context.Context) {
	backoff := time.Duration(0)
	for {
		wait := historyInterval
		err := hs.syncCtx(ctx)
		if ctx.Err() != nil {
			return
		}
		hs.note(err)
		if err != nil {
			dbg("history sync: %v", err)
			backoff = nextBackoff(backoff)
			wait = backoff
		} else {
			backoff = 0
		}
		select {
		case <-hs.kick:
		case <-time.After(wait):
		case <-ctx.Done():
			return
		}
	}
}

func (hs *historySync) poke() {
	select {
	case hs.kick <- struct{}{}:
	default:
	}
}

// note records a sync outcome and tells the user once per outage (and once
// when it recovers), instead of only in the debug log.
func (hs *historySync) note(err error) {
	var msg string
	hs.stMu.Lock()
	if err == nil {
		hs.lastOK = time.Now()
		if hs.failing {
			msg = "local history sync recovered"
		}
		hs.failing, hs.lastErr = false, ""
	} else {
		hs.lastErr = err.Error()
		if !hs.failing {
			msg = "local history sync failing, will retry: " + hs.lastErr
		}
		hs.failing = true
	}
	hs.stMu.Unlock()
	if msg != "" && hs.warn != nil {
		hs.warn(msg)
	}
}

// status is one line for dwb context.
func (hs *historySync) status() string {
	hs.stMu.Lock()
	defer hs.stMu.Unlock()
	last := "never"
	if !hs.lastOK.IsZero() {
		last = hs.lastOK.Format(time.RFC3339)
	}
	switch {
	case hs.failing:
		return fmt.Sprintf("sync: failing (%s); last success %s", hs.lastErr, last)
	case hs.lastOK.IsZero():
		return "sync: pending; last success never"
	}
	return "sync: ok; last success " + last
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`(?i)((?:host_token|client_token|x-dwb-key|dwb_key)\\?"?\s*[:=]\s*\\?"?)[A-Za-z0-9._~+/=-]{8,}`),
}

// redact masks the host token, known keys and common dwb token patterns in
// an event line. It cannot recognise arbitrary secrets.
func (hs *historySync) redact(line []byte) []byte {
	for _, sec := range append([]string{hs.token}, hs.secrets...) {
		if len(sec) >= 8 {
			line = bytes.ReplaceAll(line, []byte(sec), []byte("[REDACTED]"))
		}
	}
	for _, re := range secretPatterns {
		line = re.ReplaceAll(line, []byte("${1}[REDACTED]"))
	}
	return line
}
