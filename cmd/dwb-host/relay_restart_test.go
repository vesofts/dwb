package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

// fakeRelay is a minimal /v1/host/next + /v1/host/reply relay whose process
// "restarts" (new boot id, pending requests forgotten) on demand.
type fakeRelay struct {
	mu       sync.Mutex
	boot     string // "" = an older relay that sends no boot header
	queue    []*proto.Request
	known    map[string]bool // requests this relay process handed out and still waits for
	answered map[string]bool
	replies  []proto.Response // every reply POST received, known or not
	failNext int              // next N polls answer 502 (proxy hiccup / short outage)
	dropNext int              // next N replies fail at the network level
	refuse   int              // HTTP status for every reply (e.g. 403), 0 = normal
}

func newFakeRelay(boot string) *fakeRelay {
	return &fakeRelay{boot: boot, known: map[string]bool{}, answered: map[string]bool{}}
}

func (f *fakeRelay) push(pr *proto.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, pr)
	f.known[pr.ID] = true
}

func (f *fakeRelay) restart(boot string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boot, f.queue, f.known, f.answered = boot, nil, map[string]bool{}, map[string]bool{}
}

func (f *fakeRelay) repliesFor(id string) []proto.Response {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []proto.Response
	for _, r := range f.replies {
		if r.ID == id {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/v1/host/next":
		deadline := time.Now().Add(100 * time.Millisecond)
		for {
			f.mu.Lock()
			if f.failNext > 0 {
				f.failNext--
				f.mu.Unlock()
				http.Error(w, "bad gateway", http.StatusBadGateway)
				return
			}
			if f.boot != "" {
				w.Header().Set(proto.HeaderRelayBoot, f.boot)
			}
			if len(f.queue) > 0 {
				pr := f.queue[0]
				f.queue = f.queue[1:]
				f.mu.Unlock()
				_ = json.NewEncoder(w).Encode(pr)
				return
			}
			f.mu.Unlock()
			if time.Now().After(deadline) {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	case "/v1/host/reply":
		var resp proto.Response
		_ = json.NewDecoder(r.Body).Decode(&resp)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.dropNext > 0 {
			f.dropNext--
			hj, _ := w.(http.Hijacker)
			if c, _, err := hj.Hijack(); err == nil {
				c.Close() // the reply never got an answer: a network error to the host
			}
			return
		}
		if f.refuse != 0 {
			http.Error(w, "refused", f.refuse)
			return
		}
		f.replies = append(f.replies, resp)
		if f.boot != "" { // older relays answer every reply with a bare 204
			switch {
			case f.known[resp.ID]:
				delete(f.known, resp.ID)
				f.answered[resp.ID] = true
				w.Header().Set(proto.HeaderReply, proto.ReplyOK)
			case f.answered[resp.ID]:
				w.Header().Set(proto.HeaderReply, proto.ReplyDup)
			default:
				w.Header().Set(proto.HeaderReply, proto.ReplyUnknown)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

func newLoopHost(t *testing.T, f *fakeRelay) *host {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // device identity goes to a throwaway home
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	h := &host{
		relay:  srv.URL,
		token:  "tok",
		dir:    t.TempDir(),
		http:   &http.Client{Timeout: 5 * time.Second},
		input:  make(chan string, 64),
		bgJobs: map[int]*bgJob{},
		bgSig:  make(chan struct{}, 1),
		reads:  map[string]string{},
		ui:     &ui{},
	}
	h.ctl.mode = "full"
	return h
}

func waitUntil(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for !ok() {
		if time.Now().After(end) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func userMsg(rs []proto.Response, msg string) bool {
	for _, r := range rs {
		if strings.Contains(r.Output, msg) {
			return true
		}
		for _, s := range r.Steer {
			if strings.Contains(s, msg) {
				return true
			}
		}
	}
	return false
}

// The incident: relay restarts while an old dwb wait is blocked on the host;
// the agent retries the wait on the new relay; the user's message must reach
// the new wait, and the old one must not swallow it. A command already
// running when the relay restarts must finish, not be killed.
func TestRelayRestartOldWaitDoesNotStealMessage(t *testing.T) {
	f := newFakeRelay("boot-A")
	h := newLoopHost(t, f)
	f.push(&proto.Request{ID: "old-wait", Op: proto.OpWait, Timeout: 600})
	f.push(&proto.Request{ID: "running", Op: proto.OpBash, Stdin: "sleep 1; echo finished-ok", Timeout: 30})
	go h.loop()
	waitUntil(t, 3*time.Second, "old wait to start", func() bool { return h.waiting() })
	time.Sleep(100 * time.Millisecond)

	f.restart("boot-B") // relay process restarted: forgets old-wait
	f.push(&proto.Request{ID: "new-wait", Op: proto.OpWait, Timeout: 600})
	waitUntil(t, 3*time.Second, "new wait to be fetched", func() bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		return len(f.queue) == 0
	})
	time.Sleep(200 * time.Millisecond) // the new wait is now blocked too

	for i := 0; i < 20; i++ { // repeat: with two competing waits a single try may get lucky
		msg := "hello-" + string(rune('a'+i))
		id := "new-wait"
		if i > 0 {
			id = "wait-" + msg
			f.push(&proto.Request{ID: id, Op: proto.OpWait, Timeout: 600})
			time.Sleep(50 * time.Millisecond)
		}
		h.input <- msg
		waitUntil(t, 3*time.Second, "reply to "+id, func() bool { return len(f.repliesFor(id)) > 0 })
		if got := f.repliesFor(id); !userMsg(got, msg) {
			t.Fatalf("round %d: the current wait %s did not get the user's message: %+v", i, id, got)
		}
	}
	if userMsg(f.repliesFor("old-wait"), "hello-") {
		t.Fatalf("the stale wait took a user message")
	}
	waitUntil(t, 5*time.Second, "running command to finish", func() bool { return len(f.repliesFor("running")) > 0 })
	if r := f.repliesFor("running")[0]; !strings.Contains(r.Output, "finished-ok") || r.ExitCode != 0 {
		t.Fatalf("the running command was disturbed by the relay restart: %+v", r)
	}
}

// A short outage without a relay restart (same boot id, or an older relay
// without one) must not cancel the wait.
func TestNetworkBlipKeepsWait(t *testing.T) {
	for _, boot := range []string{"boot-A", ""} {
		t.Run("boot="+boot, func(t *testing.T) {
			f := newFakeRelay(boot)
			h := newLoopHost(t, f)
			f.push(&proto.Request{ID: "w1", Op: proto.OpWait, Timeout: 600})
			go h.loop()
			waitUntil(t, 3*time.Second, "wait to start", func() bool { return h.waiting() })
			f.mu.Lock()
			f.failNext = 2
			f.mu.Unlock()
			waitUntil(t, 10*time.Second, "outage to pass", func() bool {
				f.mu.Lock()
				defer f.mu.Unlock()
				return f.failNext == 0
			})
			time.Sleep(300 * time.Millisecond)
			if !h.waiting() {
				t.Fatalf("the wait was cancelled by a network blip")
			}
			h.input <- "after-blip"
			waitUntil(t, 3*time.Second, "reply", func() bool { return len(f.repliesFor("w1")) > 0 })
			if !userMsg(f.repliesFor("w1"), "after-blip") {
				t.Fatalf("wait lost the message: %+v", f.repliesFor("w1"))
			}
		})
	}
}

// A wait reply carrying the user's message that the relay no longer knows
// (taken in the instant of a restart, or after the client gave up) puts the
// message back for the next wait instead of losing it.
func TestUnknownReplyRequeuesUserMessage(t *testing.T) {
	f := newFakeRelay("boot-B")
	h := newLoopHost(t, f)
	h.relayBoot = "boot-B"
	h.send(&proto.Response{ID: "forgotten", Output: userBlock("lost-msg"), Steer: []string{"typed-too"}}, "lost-msg")
	got := h.drainInput()
	if strings.Join(got, "|") != "lost-msg|typed-too" {
		t.Fatalf("requeued %q, want the message and the steer back in order", got)
	}
}

// A reply that already reached the relay (dup) or an older relay's bare 204
// must not requeue: that would show the message to the agent twice.
func TestKnownOrLegacyReplyNotRequeued(t *testing.T) {
	for _, boot := range []string{"boot-A", ""} {
		f := newFakeRelay(boot)
		h := newLoopHost(t, f)
		f.push(&proto.Request{ID: "w"})
		h.send(&proto.Response{ID: "w", Output: userBlock("m")}, "m")
		h.send(&proto.Response{ID: "w", Output: userBlock("m")}, "m") // dup
		if got := h.drainInput(); len(got) != 0 {
			t.Fatalf("boot=%q: requeued %q", boot, got)
		}
	}
}

// A reply lost to a network error is retried, so a taken message reaches the
// relay instead of vanishing; the relay sees it once.
func TestReplyRetriedAfterNetworkError(t *testing.T) {
	f := newFakeRelay("boot-A")
	h := newLoopHost(t, f)
	f.push(&proto.Request{ID: "w"})
	f.mu.Lock()
	f.dropNext = 2
	f.mu.Unlock()
	h.send(&proto.Response{ID: "w", Output: userBlock("retry-me")}, "retry-me")
	if rs := f.repliesFor("w"); len(rs) != 1 || !userMsg(rs, "retry-me") {
		t.Fatalf("replies %+v, want exactly one with the message", rs)
	}
	if got := h.drainInput(); len(got) != 0 {
		t.Fatalf("requeued %q after a successful retry", got)
	}
}

// A wait the old relay handed out whose goroutine starts only after the poll
// saw the new relay is cancelled at once, leaving the message alone.
func TestWaitFromReplacedRelayCancelledAtStart(t *testing.T) {
	h := newLoopHost(t, newFakeRelay("boot-B"))
	h.noteRelayBoot("boot-B")
	h.input <- "keep-me"
	var resp proto.Response
	if msg, live := h.wait("late", "boot-A", "", 600, &resp); live || msg != "" {
		t.Fatalf("stale wait ran: live=%v msg=%q", live, msg)
	}
	if got := h.drainInput(); len(got) != 1 || got[0] != "keep-me" {
		t.Fatalf("input %q, want the message untouched", got)
	}
	if h.waiting() {
		t.Fatalf("a cancelled wait is still registered")
	}
}

// Boot transitions: same id or a header-less answer keeps waits; a new id
// (including an older relay upgraded to one that sends it) cancels them.
func TestNoteRelayBoot(t *testing.T) {
	cases := []struct {
		from, to string
		cancel   bool
	}{
		{"A", "A", false},
		{"", "", false},
		{"A", "", true}, // a header-less 200/204 cannot come from relay A
		{"A", "B", true},
		{"", "B", true}, // older relay replaced by a new build
	}
	for _, c := range cases {
		h := &host{relayBoot: c.from}
		cancel, _ := h.openWaitFor("w", c.from)
		h.noteRelayBoot(c.to)
		select {
		case <-cancel:
			if !c.cancel {
				t.Errorf("%q -> %q cancelled the wait", c.from, c.to)
			}
		default:
			if c.cancel {
				t.Errorf("%q -> %q kept the wait", c.from, c.to)
			}
		}
	}
}

// A wait an older, header-less relay handed out, starting only after the
// poll saw a new relay, is stale too.
func TestHeaderlessWaitAfterUpgradeCancelled(t *testing.T) {
	h := newLoopHost(t, newFakeRelay("boot-B"))
	h.noteRelayBoot("boot-B")
	h.input <- "keep-me"
	var resp proto.Response
	if _, live := h.wait("late", "", "", 600, &resp); live {
		t.Fatal("a wait from the replaced header-less relay ran")
	}
	if got := h.drainInput(); len(got) != 1 {
		t.Fatalf("input %q", got)
	}
}

// A refused reply (403/401/410) does not take the user's message with it.
func TestRefusedReplyKeepsMessage(t *testing.T) {
	for _, code := range []int{http.StatusForbidden, http.StatusUnauthorized, http.StatusGone} {
		f := newFakeRelay("boot-A")
		f.refuse = code
		h := newLoopHost(t, f)
		h.send(&proto.Response{ID: "w", Output: userBlock("m")}, "m")
		if got := h.drainInput(); len(got) != 1 || got[0] != "m" {
			t.Fatalf("%d: kept %q", code, got)
		}
	}
}

// Requeued messages are never dropped, even with the input channel full, and
// come before anything typed after them.
func TestRequeueOrderedAndLossless(t *testing.T) {
	h := newLoopHost(t, newFakeRelay("boot-A"))
	for i := 0; i < cap(h.input); i++ {
		h.input <- "newer"
	}
	h.requeue(&proto.Response{ID: "x", Steer: []string{"older-2"}}, []string{"older-1"}, "kept")
	var resp proto.Response
	if msg, live := h.wait("w1", "", "", 600, &resp); !live || msg != "older-1" {
		t.Fatalf("first wait got %q", msg)
	}
	got := h.drainInput()
	if len(got) != cap(h.input)+1 || got[0] != "older-2" || got[1] != "newer" {
		t.Fatalf("drained %d, head %q", len(got), got[:2])
	}
}

// A wait blocked on input wakes for a requeued message, and a message typed
// at the same moment does not overtake it.
func TestBlockedWaitTakesRequeuedFirst(t *testing.T) {
	h := newLoopHost(t, newFakeRelay("boot-A"))
	done := make(chan string, 1)
	go func() {
		var resp proto.Response
		msg, _ := h.wait("w", "", "", 600, &resp)
		done <- msg
	}()
	waitUntil(t, 2*time.Second, "wait open", h.waiting)
	h.requeue(&proto.Response{ID: "x"}, []string{"older"}, "kept")
	h.input <- "newer"
	if msg := <-done; msg != "older" {
		t.Fatalf("wait got %q, want the requeued message first", msg)
	}
	if got := h.drainInput(); len(got) != 1 || got[0] != "newer" {
		t.Fatalf("left %q", got)
	}
}

// Every blocked wait wakes on a requeue, not just one: two requeued messages
// reach two open waits.
func TestRequeueWakesAllWaiters(t *testing.T) {
	h := newLoopHost(t, newFakeRelay(""))
	got := make(chan string, 2)
	for _, id := range []string{"a", "b"} {
		go func(id string) {
			var resp proto.Response
			msg, _ := h.wait(id, "", "", 600, &resp)
			got <- msg
		}(id)
	}
	waitUntil(t, 2*time.Second, "two waits", func() bool {
		h.waitMu.Lock()
		defer h.waitMu.Unlock()
		return len(h.waits) == 2
	})
	h.requeue(&proto.Response{ID: "x"}, []string{"m1", "m2"}, "kept")
	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		select {
		case m := <-got:
			seen[m] = true
		case <-time.After(2 * time.Second):
			t.Fatalf("a wait was not woken; got %v", seen)
		}
	}
	if !seen["m1"] || !seen["m2"] {
		t.Fatalf("got %v", seen)
	}
}

// Replies failing in the opposite order of taking still restore typing order.
func TestRequeueRestoresTypingOrder(t *testing.T) {
	h := newLoopHost(t, newFakeRelay(""))
	ra, rb, rc := &proto.Response{ID: "a"}, &proto.Response{ID: "b"}, &proto.Response{ID: "c"}
	h.input <- "m1"
	h.input <- "m2"
	h.input <- "m3"
	m1, _, _ := h.nextInput(<-h.input, ra)
	m2, _, _ := h.nextInput(<-h.input, rb)
	rc.Steer = h.drainInputFor(rc) // m3, as the steer of a command reply
	steer := rc.Steer
	h.requeue(rc, nil, "kept")
	h.requeue(rb, []string{m2}, "kept")
	h.requeue(ra, []string{m1}, "kept")
	if got := strings.Join(h.drainInput(), ","); got != "m1,m2,m3" || len(steer) != 1 {
		t.Fatalf("order %q", got)
	}
}

// Known limit: when a newer message was already delivered in a reply that
// succeeded, an older one requeued afterwards reaches the agent later. Order
// is restored only among messages still held by the host.
func TestRequeueAfterNewerDelivered(t *testing.T) {
	h := newLoopHost(t, newFakeRelay(""))
	ra := &proto.Response{ID: "a"}
	h.input <- "m1"
	m1, _, _ := h.nextInput(<-h.input, ra)
	h.input <- "m2"
	if s := h.drainInputFor(&proto.Response{ID: "b"}); len(s) != 1 || s[0] != "m2" {
		t.Fatalf("steer %q", s) // b is delivered with m2
	}
	h.requeue(ra, []string{m1}, "kept")
	if got := h.drainInput(); len(got) != 1 || got[0] != "m1" {
		t.Fatalf("got %q", got)
	}
}
