package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

func TestInboxDurableAndIdempotent(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "inbox.json")
	b := openInbox(p)
	text := func(s string) func() (string, error) { return func() (string, error) { return s, nil } }
	if st, q := b.accept("m1", false, text("hello")); st != proto.InboxStored || !q {
		t.Fatalf("new: %s %v", st, q)
	}
	if st, q := b.accept("m1", false, text("hello")); st != proto.InboxDup || q {
		t.Fatalf("repeat: %s %v", st, q)
	}
	if st, q := b.accept("m1", true, text("hello")); st != proto.InboxDup || q {
		t.Fatalf("redeliver of a still pending message: %s %v", st, q)
	}
	b2 := openInbox(p) // host restart
	if got := b2.pendingMsgs(); len(got) != 1 || got[0].ID != "m1" || got[0].Text != "hello" {
		t.Fatalf("reloaded: %+v", got)
	}
	b2.consume([]string{"m1"})
	b3 := openInbox(p)
	if len(b3.pendingMsgs()) != 0 {
		t.Fatal("consumed must not come back after restart")
	}
	if st, q := b3.accept("m1", false, text("hello")); st != proto.InboxConsumed || q {
		t.Fatalf("consumed repeat: %s %v", st, q)
	}
	if st, q := b3.accept("m1", true, text("hello")); st != proto.InboxStored || !q {
		t.Fatalf("redeliver of a consumed message: %s %v", st, q)
	}
}

func TestInboxFull(t *testing.T) {
	old := inboxMaxPending
	inboxMaxPending = 2
	defer func() { inboxMaxPending = old }()
	b := openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	for i := 0; i < 2; i++ {
		b.accept(fmt.Sprintf("m%d", i), false, func() (string, error) { return "x", nil })
	}
	called := false
	if st, q := b.accept("m9", false, func() (string, error) { called = true; return "x", nil }); st != proto.InboxFull || q || called {
		t.Fatalf("full: %s %v called=%v", st, q, called)
	}
}

func TestInboxMemoryOnlyProvesNothing(t *testing.T) {
	b := openInbox("")
	if st, q := b.accept("m1", false, func() (string, error) { return "x", nil }); st != "" || !q {
		t.Fatalf("memory inbox: %q %v", st, q)
	}
}

func lastReplyFor(f *fakeRelay, id string) *proto.Response {
	rs := f.repliesFor(id)
	if len(rs) == 0 {
		return nil
	}
	return &rs[len(rs)-1]
}

func TestHostStoresAcksAndDeliversWebMessage(t *testing.T) {
	f := newFakeRelay("boot1")
	h := newLoopHost(t, f)
	h.inbox = openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	go h.loop()
	f.push(&proto.Request{ID: "i1", Op: proto.OpInput, Stdin: "hello", MsgID: "msg-0001"})
	waitUntil(t, 3*time.Second, "ack", func() bool { return lastReplyFor(f, "i1") != nil })
	if r := lastReplyFor(f, "i1"); r.Inbox != proto.InboxStored || len(r.MsgIDs) != 1 || r.MsgIDs[0] != "msg-0001" {
		t.Fatalf("ack: %+v", r)
	}
	f.push(&proto.Request{ID: "i2", Op: proto.OpInput, Stdin: "hello", MsgID: "msg-0001"}) // relay re-push
	waitUntil(t, 3*time.Second, "dup ack", func() bool { return lastReplyFor(f, "i2") != nil })
	if r := lastReplyFor(f, "i2"); r.Inbox != proto.InboxDup {
		t.Fatalf("re-push: %+v", r)
	}
	f.push(&proto.Request{ID: "w1", Op: proto.OpWait, Timeout: 60})
	waitUntil(t, 3*time.Second, "wait reply", func() bool { return lastReplyFor(f, "w1") != nil })
	r := lastReplyFor(f, "w1")
	if strings.Count(r.Output, "hello") != 1 || len(r.MsgIDs) != 1 || r.MsgIDs[0] != "msg-0001" || r.Inbox != "" {
		t.Fatalf("wait: %+v", r)
	}
	waitUntil(t, 3*time.Second, "consumed", func() bool { return len(h.inbox.pendingMsgs()) == 0 })
	// nothing left for the next wait: the duplicate push did not queue it twice
	f.push(&proto.Request{ID: "w2", Op: proto.OpWait, Timeout: 31})
	time.Sleep(200 * time.Millisecond)
	if r := lastReplyFor(f, "w2"); r != nil && strings.Contains(r.Output, "hello") {
		t.Fatalf("delivered twice: %+v", r)
	}
}

// More messages than the input channel holds: none dropped, order kept.
func TestHostNeverDropsWebMessagesWhenBusy(t *testing.T) {
	f := newFakeRelay("boot1")
	h := newLoopHost(t, f)
	h.inbox = openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	go h.loop()
	n := 100
	for i := 0; i < n; i++ {
		f.push(&proto.Request{ID: fmt.Sprintf("i%03d", i), Op: proto.OpInput, Stdin: fmt.Sprintf("m%03d", i), MsgID: fmt.Sprintf("msg-%04d", i)})
	}
	waitUntil(t, 30*time.Second, "all acks", func() bool {
		return lastReplyFor(f, fmt.Sprintf("i%03d", n-1)) != nil && len(h.inbox.pendingMsgs()) == n
	})
	f.push(&proto.Request{ID: "b1", Op: proto.OpBash, Stdin: "true"})
	waitUntil(t, 30*time.Second, "bash reply", func() bool { return lastReplyFor(f, "b1") != nil })
	waitUntil(t, 3*time.Second, "durable consume after bash reply", func() bool { return len(h.inbox.pendingMsgs()) == 0 })
	r := lastReplyFor(f, "b1")
	if len(r.Steer) != n || len(r.MsgIDs) != n {
		t.Fatalf("steer %d ids %d", len(r.Steer), len(r.MsgIDs))
	}
	for i := 0; i < n; i++ {
		if !strings.Contains(r.Steer[i], fmt.Sprintf("m%03d", i)) {
			t.Fatalf("order broken at %d: %q", i, r.Steer[i])
		}
	}
}

// dwb-host restarts with a stored, unconsumed message: the next wait gets it.
func TestHostRestartKeepsStoredMessage(t *testing.T) {
	p := filepath.Join(t.TempDir(), "inbox.json")
	openInbox(p).accept("msg-keep-1", false, func() (string, error) { return "survive", nil })
	f := newFakeRelay("boot1")
	h := newLoopHost(t, f)
	h.inbox = openInbox(p)
	h.restoreInbox()
	go h.loop()
	f.push(&proto.Request{ID: "w1", Op: proto.OpWait, Timeout: 60})
	waitUntil(t, 3*time.Second, "wait reply", func() bool { return lastReplyFor(f, "w1") != nil })
	waitUntil(t, 3*time.Second, "durable consume after wait reply", func() bool { return len(h.inbox.pendingMsgs()) == 0 })
	if r := lastReplyFor(f, "w1"); !strings.Contains(r.Output, "survive") || len(r.MsgIDs) != 1 {
		t.Fatalf("%+v", r)
	}
}

// The relay no longer waits for the reply: the message stays stored and
// goes to the next wait with its id.
func TestHostKeepsMessageWhenReplyUnknown(t *testing.T) {
	f := newFakeRelay("boot1")
	h := newLoopHost(t, f)
	h.inbox = openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	go h.loop()
	f.push(&proto.Request{ID: "i1", Op: proto.OpInput, Stdin: "again", MsgID: "msg-unk-01"})
	waitUntil(t, 3*time.Second, "ack", func() bool { return lastReplyFor(f, "i1") != nil })
	f.mu.Lock() // handed out, but the relay will not know it when the reply comes
	f.queue = append(f.queue, &proto.Request{ID: "w1", Op: proto.OpWait, Timeout: 60})
	f.mu.Unlock()
	waitUntil(t, 3*time.Second, "wait reply", func() bool { return lastReplyFor(f, "w1") != nil })
	time.Sleep(50 * time.Millisecond)
	if len(h.inbox.pendingMsgs()) != 1 {
		t.Fatal("an unknown reply must not consume the message")
	}
	f.push(&proto.Request{ID: "w2", Op: proto.OpWait, Timeout: 60})
	waitUntil(t, 3*time.Second, "second wait", func() bool { return lastReplyFor(f, "w2") != nil })
	if r := lastReplyFor(f, "w2"); !strings.Contains(r.Output, "again") || len(r.MsgIDs) != 1 || r.MsgIDs[0] != "msg-unk-01" {
		t.Fatalf("%+v", r)
	}
	waitUntil(t, 3*time.Second, "consumed", func() bool { return len(h.inbox.pendingMsgs()) == 0 })
}

// Review 6: an attachment that cannot be saved means the message is not
// stored: the relay is told "failed" and retries; nothing is queued.
func TestAttachmentFailureNotStored(t *testing.T) {
	f := newFakeRelay("boot1")
	h := newLoopHost(t, f)
	h.inbox = openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	h.dir = filepath.Join(t.TempDir(), "file-not-dir")
	if err := os.WriteFile(h.dir, nil, 0o600); err != nil { // .dwb-uploads cannot be created under a file
		t.Fatal(err)
	}
	resp := h.webInput(&proto.Request{ID: "i1", Op: proto.OpInput, Stdin: "see file", MsgID: "att-msg-01",
		Files: []proto.File{{Name: "a.txt", Data: []byte("x")}}}, func(string) {})
	if resp.Inbox != proto.InboxFailed || len(h.inbox.pendingMsgs()) != 0 {
		t.Fatalf("%+v pending=%d", resp, len(h.inbox.pendingMsgs()))
	}
	h.inMu.Lock()
	n := len(h.front)
	h.inMu.Unlock()
	if n != 0 {
		t.Fatal("a message not stored must not be queued")
	}
}

func TestAttachmentSavedDurably(t *testing.T) {
	h := &host{dir: t.TempDir()}
	lines, err := h.saveUploadsDurable([]proto.File{{Name: "a.txt", Data: []byte("x")}, {Name: "a.txt", Data: []byte("y")}})
	if err != nil || len(lines) != 2 || lines[0] == lines[1] {
		t.Fatalf("%v %v", lines, err)
	}
}

// Final review 5: a failed directory sync means not stored.
func TestInboxDirSyncFailureNotStored(t *testing.T) {
	b := openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	b.syncDir = func(string) error { return errors.New("eio") }
	if st, q := b.accept("m-sync-01", false, func() (string, error) { return "x", nil }); st != proto.InboxFailed || q {
		t.Fatalf("%s %v", st, q)
	}
	if len(b.pendingMsgs()) != 0 {
		t.Fatal("rolled back")
	}
}

// A resent message (relay could not confirm the agent got it) is flagged.
func TestRedeliveredMessageFlagged(t *testing.T) {
	h := &host{dir: t.TempDir(), ui: &ui{}}
	h.inbox = openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	h.inbox.accept("resent-msg-1", false, func() (string, error) { return "deploy", nil })
	h.inbox.consume([]string{"resent-msg-1"})
	var shown string
	resp := h.webInput(&proto.Request{ID: "i", Op: proto.OpInput, Stdin: "deploy", MsgID: "resent-msg-1", Redeliver: true}, func(s string) { shown = s })
	if resp.Inbox != proto.InboxStored || !strings.HasPrefix(shown, resentNote) || !strings.Contains(shown, "deploy") {
		t.Fatalf("%+v %q", resp, shown)
	}
}

// Review: a redelivery arriving while the old copy is in flight in a reply
// queues a new copy; the old reply's consume must not remove it.
func TestRedeliverWhileInFlightKeepsNewCopy(t *testing.T) {
	h := &host{dir: t.TempDir(), ui: &ui{}}
	h.inbox = openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	h.webInput(&proto.Request{ID: "i1", Op: proto.OpInput, Stdin: "go", MsgID: "flight-msg-1"}, func(string) {})
	resp := &proto.Response{}
	if msg, ok, _ := h.nextInput("", resp); !ok || msg != "go" { // taken into a reply (in flight)
		t.Fatal("precondition")
	}
	r2 := h.webInput(&proto.Request{ID: "i2", Op: proto.OpInput, Stdin: "go", MsgID: "flight-msg-1", Redeliver: true}, func(string) {})
	if r2.Inbox != proto.InboxStored {
		t.Fatalf("in-flight redelivery must be queued again: %+v", r2)
	}
	h.inbox.consume([]string{"flight-msg-1"}) // the old reply's ack
	if len(h.inbox.pendingMsgs()) != 1 {
		t.Fatal("the new copy was removed by the old ack")
	}
	if msg, ok, _ := h.nextInput("", &proto.Response{}); !ok || !strings.Contains(msg, "go") {
		t.Fatal("the new copy must be deliverable")
	}
	h.inbox.consume([]string{"flight-msg-1"})
	if len(h.inbox.pendingMsgs()) != 0 {
		t.Fatal("the second consume removes it")
	}
	// reopened from disk keeps the same view
}

// A redelivery while the copy still waits in the queue is a plain dup.
func TestRedeliverWhileQueuedIsDup(t *testing.T) {
	h := &host{dir: t.TempDir(), ui: &ui{}}
	h.inbox = openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	h.webInput(&proto.Request{ID: "i1", Op: proto.OpInput, Stdin: "go", MsgID: "queued-msg-1"}, func(string) {})
	r2 := h.webInput(&proto.Request{ID: "i2", Op: proto.OpInput, Stdin: "go", MsgID: "queued-msg-1", Redeliver: true}, func(string) {})
	h.inMu.Lock()
	n := len(h.front)
	h.inMu.Unlock()
	if r2.Inbox != proto.InboxDup || n != 1 {
		t.Fatalf("%+v front=%d", r2, n)
	}
}

func TestInboxReloadResetsCopies(t *testing.T) {
	p := filepath.Join(t.TempDir(), "inbox.json")
	b := openInbox(p)
	b.accept("copies-msg-1", false, func() (string, error) { return "x", nil })
	b.addCopy("copies-msg-1")
	b2 := openInbox(p)
	b2.consume([]string{"copies-msg-1"})
	if len(b2.pendingMsgs()) != 0 {
		t.Fatal("after a restart one consume settles it")
	}
}

func TestInboxAndAttachmentDirectorySync(t *testing.T) {
	dir := t.TempDir()
	if err := syncInboxDir(dir); err != nil {
		t.Fatal(err)
	}
	h := &host{dir: dir, inbox: openInbox(filepath.Join(dir, "inbox.json"))}
	r := h.webInput(&proto.Request{ID: "id", MsgID: "attachment", Files: []proto.File{{Name: "x.txt", Data: []byte("payload")}}}, func(string) {})
	if r.Inbox != proto.InboxStored || len(openInbox(h.inbox.path).pendingMsgs()) != 1 {
		t.Fatalf("attachment not durable: %+v", r)
	}
}

func TestInFlightRedeliveryWarningSurvivesRestart(t *testing.T) {
	p := filepath.Join(t.TempDir(), "inbox.json")
	b := openInbox(p)
	b.accept("m", false, func() (string, error) { return "deploy", nil })
	for i := 0; i < 2; i++ {
		if _, ok := b.addCopy("m"); !ok {
			t.Fatal("addCopy")
		}
		b.consume([]string{"m"}) // original reply acknowledged before restart
	}
	h := &host{inbox: openInbox(p)}
	h.restoreInbox()
	if msg, ok, _ := h.nextInput("", &proto.Response{}); !ok || msg != resentNote+"\ndeploy" {
		t.Fatalf("restored: %q", msg)
	}
}

func TestRedeliveryWarningRollsBackOnSyncFailure(t *testing.T) {
	b := openInbox(filepath.Join(t.TempDir(), "inbox.json"))
	b.accept("m", false, func() (string, error) { return "go", nil })
	b.syncDir = func(string) error { return errors.New("sync failed") }
	if _, ok := b.addCopy("m"); ok {
		t.Fatal("unexpected success")
	}
	if got := b.pendingMsgs()[0]; got.Text != "go" || got.Extra != 0 {
		t.Fatalf("not rolled back: %+v", got)
	}
}
