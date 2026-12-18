package main

// Acknowledging web console messages (proto.Response.MsgIDs).
//
// After dwb has written a response to its stdout, which is the agent's tool
// output, it tells the relay the message ids it printed: one short POST
// /v1/client/ack. Ids the relay does not report settled wait in
// .dwb/acks/, under the client token they were printed under, and
// ride on later calls of that same token (proto.Request.Ack), at most
// maxAckTries times. They are kept one file per id (see acksDir), so
// parallel dwb processes need no lock. An ack means "printed
// to the agent", never "the agent acted on it". Nothing is printed about
// acks and the exit code is unchanged.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

const (
	maxAcks     = 500 // entries kept (newest)
	maxAckTries = 5   // calls an unsettled id rides on before it is dropped
)

var ackTimeout = 3 * time.Second

// Pending acks are one file per id, .dwb/acks/<token hash>/<msg id>, so
// parallel dwb processes never rewrite each other's state and no lock is
// needed: adding creates a file, settling removes it, a try rewrites only
// that id's own file (its content is the try count).
func acksDir(tok string) string { return filepath.Join(stateDir, "acks", tokHash(tok)) }

func tokHash(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:8])
}

// safeID: msg ids are [A-Za-z0-9_-]{8,64} (the relay enforces it); anything
// else is never used as a file name.
func safeID(id string) bool {
	if len(id) < 8 || len(id) > 64 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func writeFileAtomic(p string, data []byte) {
	tmp, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil && cerr == nil {
		_ = os.Rename(tmp.Name(), p)
	}
	_ = os.Remove(tmp.Name())
}

func addAcks(tok string, ids []string) {
	dir := acksDir(tok)
	if os.MkdirAll(dir, 0o700) != nil {
		return
	}
	for _, id := range ids {
		if safeID(id) {
			writeFileAtomic(filepath.Join(dir, id), []byte("0"))
		}
	}
	trimAcks(dir)
}

// trimAcks keeps the newest maxAcks ids.
func trimAcks(dir string) {
	es, _ := os.ReadDir(dir)
	type f struct {
		name string
		t    time.Time
	}
	var fs []f
	for _, e := range es {
		if fi, err := e.Info(); err == nil && safeID(e.Name()) {
			fs = append(fs, f{e.Name(), fi.ModTime()})
		}
	}
	if len(fs) <= maxAcks {
		return
	}
	sort.Slice(fs, func(i, j int) bool { return fs[i].t.Before(fs[j].t) })
	for _, x := range fs[:len(fs)-maxAcks] {
		_ = os.Remove(filepath.Join(dir, x.name))
	}
}

// acksFor: pending ids printed under tok.
func acksFor(tok string) []string {
	es, _ := os.ReadDir(acksDir(tok))
	var ids []string
	for _, e := range es {
		if safeID(e.Name()) {
			ids = append(ids, e.Name())
		}
	}
	return ids
}

// settleAcks removes the settled ids of tok; tried (sent but not settled)
// count a try and go once they reach maxAckTries.
func settleAcks(tok string, settled, tried []string) {
	dir := acksDir(tok)
	done := map[string]bool{}
	for _, id := range settled {
		if safeID(id) {
			done[id] = true
			_ = os.Remove(filepath.Join(dir, id))
		}
	}
	for _, id := range tried {
		if !safeID(id) || done[id] {
			continue
		}
		p := filepath.Join(dir, id)
		data, err := os.ReadFile(p)
		if err != nil {
			continue // settled meanwhile by another process
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(data)))
		if n+1 >= maxAckTries {
			_ = os.Remove(p)
		} else {
			writeFileAtomic(p, []byte(strconv.Itoa(n+1)))
		}
	}
}

// ackPrinted records ids as printed and tries once to tell the relay.
func (s *session) ackPrinted(ids []string) {
	if len(ids) == 0 {
		return
	}
	addAcks(s.ClientToken, ids)
	body, _ := json.Marshal(map[string][]string{"ack": ids})
	hr, _ := http.NewRequest("POST", s.Relay+"/v1/client/ack", bytes.NewReader(body))
	hr.Header.Set("Authorization", "Bearer "+s.ClientToken)
	hr.Header.Set("Content-Type", "application/json")
	hr.Header.Set(proto.HeaderClientAck, "1")
	resp, err := (&http.Client{Timeout: ackTimeout}).Do(hr)
	if err != nil {
		return // kept: the next call carries them
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var body struct {
			Acked []string `json:"acked"`
		}
		if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body) == nil {
			settleAcks(s.ClientToken, body.Acked, nil) // only what the relay settled
		}
	case http.StatusUnauthorized, http.StatusNotFound, http.StatusMethodNotAllowed:
		settleAcks(s.ClientToken, ids, nil) // token gone, or an older relay: nobody could ever take them
	}
}

// printExtras prints what a call whose own output is not shown (join's
// context) carried for the agent, user messages above all, and acks them.
func (s *session) printExtras(w io.Writer, r *proto.Response) {
	if len(r.Steer) == 0 && len(r.BGDone) == 0 {
		return
	}
	if _, err := renderTo(w, &proto.Response{Steer: r.Steer, BGDone: r.BGDone}); err == nil && r.Inbox == "" {
		s.ackPrinted(r.MsgIDs)
	}
}

// callWithAcks is call carrying this token's pending acks. The relay answers
// with the ids it settled ("acked" on the first response); an empty list
// keeps the others for another try, a missing key means an older relay that
// can never take them.
func (s *session) callWithAcks(req *proto.Request) (*proto.Response, error) {
	req.Ack = acksFor(s.ClientToken)
	resp, err := s.post("/v1/client/call", req)
	if err == nil && len(req.Ack) > 0 {
		if resp.Acked == nil {
			settleAcks(s.ClientToken, req.Ack, nil)
		} else {
			settleAcks(s.ClientToken, resp.Acked, req.Ack)
		}
	}
	for err == nil && resp.Pending {
		resp, err = s.post("/v1/client/result", map[string]string{"id": resp.ID})
	}
	return resp, err
}
