package main

// Durable inbox for web console messages (proto.Request.MsgID).
//
// A message is written here (fsynced, atomic rename) before dwb-host tells
// the relay it has it (Response.Inbox), so a host restart cannot lose an
// acknowledged message. It stays pending until a reply carrying it to the
// agent is taken by the relay; then its id moves to a bounded consumed list
// so a repeated push is recognised. The relay sends Redeliver when it lost
// such a reply (restart, never fetched): a consumed message is queued again.
// The agent therefore gets each message at least once, never "exactly once".

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

var (
	inboxMaxPending  = 256
	inboxMaxBytes    = 64 << 20
	inboxKeepConsume = 1000 // consumed ids remembered to recognise repeats
)

type inboxMsg struct {
	ID   string `json:"id"`
	Text string `json:"text"`
	// Extra: further copies queued by a redelivery while an earlier copy was
	// in flight in a reply; each consume takes one copy, so the old reply's
	// ack cannot remove the new one.
	Extra int `json:"extra,omitempty"`
}

type inbox struct {
	path     string // "" keeps it in memory: nothing proven durable
	syncDir  func(string) error
	mu       sync.Mutex
	Pending  []inboxMsg `json:"pending"`
	Consumed []string   `json:"consumed"`
}

func openInbox(path string) *inbox {
	b := &inbox{path: path}
	if path != "" {
		if data, err := os.ReadFile(path); err == nil {
			if err := json.Unmarshal(data, b); err != nil {
				dbg("inbox: unreadable %s: %v", path, err)
			}
			for i := range b.Pending { // copies in flight died with the old process; one copy is queued again
				if b.Pending[i].Extra > 0 { // Older inboxes recorded copies without the warning.
					b.Pending[i].Text = markResent(b.Pending[i].Text)
				}
				b.Pending[i].Extra = 0
			}
		}
	}
	return b
}

func (b *inbox) pendingMsgs() []inboxMsg {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]inboxMsg(nil), b.Pending...)
}

// accept stores message id, building its text with mk only when it is new.
// It returns the acknowledgement for the relay and whether to queue the
// message for the agent. A failed write answers "full": not stored, the relay
// keeps it and retries.
func (b *inbox) accept(id string, redeliver bool, mk func() (string, error)) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, m := range b.Pending {
		if m.ID == id {
			return proto.InboxDup, false
		}
	}
	consumedAt := -1
	for i, c := range b.Consumed {
		if c == id {
			consumedAt = i
		}
	}
	if consumedAt >= 0 && !redeliver {
		return proto.InboxConsumed, false
	}
	size := 0
	for _, m := range b.Pending {
		size += len(m.Text)
	}
	if len(b.Pending) >= inboxMaxPending || size >= inboxMaxBytes {
		return proto.InboxFull, false
	}
	text, err := mk()
	if err != nil {
		dbg("inbox: %v", err)
		return proto.InboxFailed, false
	}
	oldPending, oldConsumed := b.Pending, b.Consumed
	if consumedAt >= 0 {
		b.Consumed = append(append([]string{}, b.Consumed[:consumedAt]...), b.Consumed[consumedAt+1:]...)
	}
	b.Pending = append(append([]inboxMsg{}, b.Pending...), inboxMsg{ID: id, Text: text})
	if b.path == "" {
		return "", true
	}
	if err := b.saveLocked(); err != nil {
		dbg("inbox: %v", err)
		b.Pending, b.Consumed = oldPending, oldConsumed
		return proto.InboxFailed, false
	}
	return proto.InboxStored, true
}

// consume marks ids as handed to the relay for the agent.
func (b *inbox) consume(ids []string) {
	if len(ids) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	drop := map[string]bool{}
	for _, id := range ids {
		drop[id] = true
	}
	var keep []inboxMsg
	changed := false
	for _, m := range b.Pending {
		if drop[m.ID] {
			changed = true
			if m.Extra > 0 { // a newer copy is still queued
				m.Extra--
				keep = append(keep, m)
				continue
			}
			b.Consumed = append(b.Consumed, m.ID)
			continue
		}
		keep = append(keep, m)
	}
	if !changed {
		return
	}
	b.Pending = keep
	if n := len(b.Consumed); n > inboxKeepConsume {
		b.Consumed = append([]string(nil), b.Consumed[n-inboxKeepConsume:]...)
	}
	if b.path != "" {
		if err := b.saveLocked(); err != nil { // worst case it is delivered again: at least once
			dbg("inbox: %v", err)
		}
	}
}

func (b *inbox) saveLocked() error {
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	dir := filepath.Dir(b.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(b.path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_ = tmp.Chmod(0o600)
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), b.path); err != nil {
		return err
	}
	if b.syncDir != nil { // test seam
		return b.syncDir(dir)
	}
	return syncInboxDir(dir) // the rename is durable only once the directory is synced
}

// addCopy records one more queued copy of a pending message, durably
// before it is acknowledged. It returns the message text, or false when it
// is not pending or the write failed.
func (b *inbox) addCopy(id string) (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for i := range b.Pending {
		if b.Pending[i].ID != id {
			continue
		}
		old := b.Pending[i]
		b.Pending[i].Text = markResent(old.Text)
		b.Pending[i].Extra++
		if b.path != "" {
			if err := b.saveLocked(); err != nil {
				dbg("inbox: %v", err)
				b.Pending[i] = old
				return "", false
			}
		}
		return b.Pending[i].Text, true
	}
	return "", false
}

func inboxPath(relay, code string) string {
	if code == "" {
		return ""
	}
	return filepath.Join(sessionHistoryDir(relay, code), "inbox.json")
}

// restoreInbox queues the messages a previous dwb-host process stored but
// never handed on, ahead of anything new.
func (h *host) restoreInbox() {
	if h.inbox == nil {
		return
	}
	h.inMu.Lock()
	defer h.inMu.Unlock()
	for _, m := range h.inbox.pendingMsgs() {
		h.inSeq++
		h.pushFrontLocked(queuedMsg{seq: h.inSeq, text: m.Text, id: m.ID})
	}
}

// webInput takes a console message with a MsgID: stored durably first, then
// queued for the agent without any size limit, so none is dropped.
func (h *host) webInput(pr *proto.Request, show func(text string)) *proto.Response {
	resp := &proto.Response{ID: pr.ID}
	defer func() {
		h.inMu.Lock()
		delete(h.inputSeq, pr.ID)
		h.inMu.Unlock()
	}()
	if h.inbox == nil {
		h.inbox = openInbox("")
	}
	var text string
	status, queue := h.inbox.accept(pr.MsgID, pr.Redeliver, func() (string, error) {
		lines, err := h.saveUploadsDurable(pr.Files)
		if err != nil {
			return "", err
		}
		text = strings.TrimSpace(strings.Join(append([]string{pr.Stdin}, lines...), "\n"))
		if pr.Redeliver { // the agent may have seen it already (e.g. in a sandbox it left)
			text = markResent(text)
		}
		return text, nil
	})
	if status == proto.InboxDup && pr.Redeliver && !h.isQueued(pr.MsgID) {
		// pending but not waiting in the queue: an earlier copy is in flight
		// in a reply the relay lost track of. Queue another copy.
		if t, ok := h.inbox.addCopy(pr.MsgID); ok {
			status, queue = proto.InboxStored, true
			text = t
		} else {
			status = proto.InboxFailed
		}
	}
	if resp.Inbox = status; status != "" {
		resp.MsgIDs = []string{pr.MsgID}
	}
	if queue {
		if text == "" { // redelivered: rebuilt from the inbox
			for _, m := range h.inbox.pendingMsgs() {
				if m.ID == pr.MsgID {
					text = m.Text
				}
			}
		}
		h.inMu.Lock()
		seq, ok := h.inputSeq[pr.ID]
		if !ok {
			h.inSeq++
			seq = h.inSeq
		}
		h.pushFrontLocked(queuedMsg{seq: seq, text: text, id: pr.MsgID})
		h.inMu.Unlock()
		show(text)
	}
	return resp
}

// showWebInput prints a newly queued console message and records it in the
// session transcript with its msg_id (shown here, not yet read by the agent).
func (h *host) showWebInput(pr *proto.Request, text string) {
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
	go h.post(map[string]any{"kind": "user", "source": "web", "text": pr.Stdin, "files": names, "msg_id": pr.MsgID})
}

// saveUploadsDurable is saveUploads for durable messages: every file is
// synced before the message counts as stored, and any failure undoes the
// files written so far, so the relay keeps the message and retries.
func (h *host) saveUploadsDurable(files []proto.File) ([]string, error) {
	if len(files) == 0 {
		return nil, nil
	}
	dir := filepath.Join(h.dir, ".dwb-uploads")
	if privatePath(dir) || !h.inside(dir) {
		return nil, os.ErrPermission
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if st, err := os.Lstat(dir); err != nil || !st.IsDir() {
		return nil, os.ErrPermission
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	var lines, written []string
	undo := func(err error) ([]string, error) {
		for _, p := range written {
			_ = os.Remove(p)
		}
		return nil, err
	}
	stamp := time.Now().Format("150405")
	for i, f := range files {
		name := unsafeName.ReplaceAllString(filepath.Base(f.Name), "_")
		p := filepath.Join(dir, fmt.Sprintf("%s-%d-%s", stamp, i, name))
		fh, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return undo(err)
		}
		written = append(written, p)
		_, err = fh.Write(f.Data)
		if err == nil {
			err = fh.Sync()
		}
		if cerr := fh.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return undo(err)
		}
		rel, _ := filepath.Rel(h.dir, p)
		hint := ""
		switch strings.ToLower(filepath.Ext(name)) {
		case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp":
			hint = ", an image: view it with dwb pull-img " + rel
		}
		lines = append(lines, fmt.Sprintf("[attached file: %s (%d bytes)%s]", rel, len(f.Data), hint))
	}
	if err := syncInboxDir(dir); err != nil {
		return undo(err)
	}
	return lines, nil
}

// reserveInputSeq fixes a console message's place in the agent's queue in
// the order the relay sent it: handlers run concurrently and finish their
// disk writes in any order.
func (h *host) reserveInputSeq(pr *proto.Request) {
	if pr.Op != proto.OpInput || pr.MsgID == "" {
		return
	}
	h.inMu.Lock()
	defer h.inMu.Unlock()
	if h.inputSeq == nil {
		h.inputSeq = map[string]uint64{}
	}
	h.inSeq++
	h.inputSeq[pr.ID] = h.inSeq
}

// resentNote marks a message the relay resent because it could not confirm
// the agent got it before.
const resentNote = "[RESENT: this message may already have reached you before; if you have handled it, do not act on it twice]"

// queuedLocked: a copy of console message id waits in the agent queue.
func (h *host) isQueued(id string) bool {
	h.inMu.Lock()
	defer h.inMu.Unlock()
	for _, m := range h.front {
		if m.id == id {
			return true
		}
	}
	return false
}

func markResent(text string) string {
	if strings.HasPrefix(text, resentNote+"\n") {
		return text
	}
	return resentNote + "\n" + text
}
