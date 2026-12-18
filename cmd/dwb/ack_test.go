package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/vesofts/dwb/internal/proto"
)

type fakeRelay struct {
	mu      sync.Mutex
	acks    [][]string // bodies of /v1/client/ack
	calls   []proto.Request
	ackCode int    // status for /v1/client/ack (0 = 200 with every id settled)
	ackBody string // body for it ("" = all ids settled)
	resp    proto.Response
	hdr     []string // X-Dwb-Ack header per request
}

func (f *fakeRelay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hdr = append(f.hdr, r.Header.Get(proto.HeaderClientAck))
	switch r.URL.Path {
	case "/v1/client/ack":
		var b struct{ Ack []string }
		_ = json.NewDecoder(r.Body).Decode(&b)
		f.acks = append(f.acks, b.Ack)
		if f.ackCode != 0 && f.ackCode != 200 {
			w.WriteHeader(f.ackCode)
			return
		}
		if f.ackBody != "" {
			w.Write([]byte(f.ackBody))
			return
		}
		json.NewEncoder(w).Encode(map[string][]string{"acked": b.Ack})
	case "/v1/client/call":
		var pr proto.Request
		_ = json.NewDecoder(r.Body).Decode(&pr)
		f.calls = append(f.calls, pr)
		resp := f.resp
		if resp.Acked == nil {
			resp.Acked = pr.Ack // settle all by default
		}
		m := map[string]any{"output": resp.Output, "exit_code": 0, "steer": resp.Steer, "msg_ids": resp.MsgIDs}
		if len(pr.Ack) > 0 {
			m["acked"] = append([]string{}, resp.Acked...)
		}
		_ = json.NewEncoder(w).Encode(m)
	}
}

func inTemp(t *testing.T) {
	t.Helper()
	wd, _ := os.Getwd()
	if err := os.Chdir(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chdir(wd) })
}

func TestRenderUnchangedAndAckedAfterOutput(t *testing.T) {
	inTemp(t)
	f := &fakeRelay{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	s := &session{Relay: srv.URL, ClientToken: "tok"}
	resp := &proto.Response{Output: "=== [USER MESSAGE] ===\nhi\n=== [END USER MESSAGE] ===", Steer: []string{"more"}, MsgIDs: []string{"m-0001", "m-0002"}}
	var withIDs, without bytes.Buffer
	code, err := renderTo(&withIDs, resp)
	plain := *resp
	plain.MsgIDs = nil
	renderTo(&without, &plain)
	if err != nil || code != 0 || withIDs.String() != without.String() {
		t.Fatalf("output must not change: %q vs %q", withIDs.String(), without.String())
	}
	s.ackPrinted(resp.MsgIDs)
	if len(f.acks) != 1 || len(f.acks[0]) != 2 {
		t.Fatalf("acks: %v", f.acks)
	}
	if len(acksFor("tok")) != 0 {
		t.Fatal("an accepted ack is cleared")
	}
}

func TestAckKeptWhenRelayUnreachableAndSentWithNextCall(t *testing.T) {
	inTemp(t)
	f := &fakeRelay{ackCode: 502}
	srv := httptest.NewServer(f)
	defer srv.Close()
	s := &session{Relay: srv.URL, ClientToken: "tok"}
	s.ackPrinted([]string{"m-keep-01"})
	if got := acksFor("tok"); len(got) != 1 {
		t.Fatalf("kept: %v", got)
	}
	// next dwb process
	f.ackCode = 0
	if _, err := s.callWithAcks(&proto.Request{Op: proto.OpPing}); err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 1 || len(f.calls[0].Ack) != 1 || f.calls[0].Ack[0] != "m-keep-01" {
		t.Fatalf("piggyback: %+v", f.calls)
	}
	if len(acksFor("tok")) != 0 {
		t.Fatal("cleared once the relay answered the call")
	}
	// no automatic repetition: nothing left to send
	s.callWithAcks(&proto.Request{Op: proto.OpPing})
	if len(f.calls[1].Ack) != 0 {
		t.Fatalf("acks repeated: %v", f.calls[1].Ack)
	}
	for _, h := range f.hdr {
		if h != "1" {
			t.Fatalf("capability header missing: %v", f.hdr)
		}
	}
}

func TestAckNotSentWhenOutputFailed(t *testing.T) {
	inTemp(t)
	if _, err := renderTo(failWriter{}, &proto.Response{Output: "x", MsgIDs: []string{"m1-aaaaaaa"}}); err == nil {
		t.Fatal("write error must be reported, so no ack is sent")
	}
}

func TestAckFileBounded(t *testing.T) {
	inTemp(t)
	var ids []string
	for i := 0; i < maxAcks+50; i++ {
		ids = append(ids, "id-"+string(rune('a'+i%26))+"-"+itoa(i)+"-pad")
	}
	addAcks("tok", ids)
	if n := len(acksFor("tok")); n != maxAcks {
		t.Fatalf("bounded: %d", n)
	}
}

type failWriter struct{}

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func itoa(i int) string { b, _ := json.Marshal(i); return string(b) }

// Final review 2: only the ids the relay reports settled leave the file.
func TestOnlySettledAcksDropped(t *testing.T) {
	inTemp(t)
	f := &fakeRelay{ackBody: `{"acked":["m-a-000001"]}`, ackCode: 200}
	srv := httptest.NewServer(f)
	defer srv.Close()
	s := &session{Relay: srv.URL, ClientToken: "tok"}
	s.ackPrinted([]string{"m-a-000001", "m-b-000001"})
	if got := acksFor("tok"); len(got) != 1 || got[0] != "m-b-000001" {
		t.Fatalf("left: %v", got)
	}
	f.resp = proto.Response{Output: "ok", Acked: []string{"m-b-000001"}}
	if _, err := s.callWithAcks(&proto.Request{Op: proto.OpPing}); err != nil {
		t.Fatal(err)
	}
	if len(acksFor("tok")) != 0 {
		t.Fatal("settled by the call's response")
	}
}

// An older relay without /v1/client/ack: give up rather than resend forever.
func TestOldRelayAcksDropped(t *testing.T) {
	inTemp(t)
	f := &fakeRelay{ackCode: 404}
	srv := httptest.NewServer(f)
	defer srv.Close()
	(&session{Relay: srv.URL, ClientToken: "tok"}).ackPrinted([]string{"m-old-00001"})
	if len(acksFor("tok")) != 0 {
		t.Fatal("an older relay can never take them")
	}
}

// Final review 3: user messages arriving with join's context call are
// printed and acknowledged, not swallowed.
func TestJoinContextSteerPrinted(t *testing.T) {
	inTemp(t)
	f := &fakeRelay{ackCode: 200, ackBody: `{"acked":["join-msg-01"]}`}
	f.resp = proto.Response{Output: "ctx", Steer: []string{"hello from web"}, MsgIDs: []string{"join-msg-01"}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	var out bytes.Buffer
	s := &session{Relay: srv.URL, ClientToken: "tok"}
	s.printExtras(&out, &f.resp)
	if !bytes.Contains(out.Bytes(), []byte("hello from web")) || bytes.Contains(out.Bytes(), []byte("ctx")) {
		t.Fatalf("%q", out.String())
	}
	if len(f.acks) != 1 || len(acksFor("tok")) != 0 {
		t.Fatalf("acks %v left %v", f.acks, acksFor("tok"))
	}
}

// ---- review round 3 ----

// 3: parallel dwb processes adding acks lose none.
func TestAcksConcurrentNoLoss(t *testing.T) {
	inTemp(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			addAcks("tok", []string{"c-" + itoa(i) + "-xxxxxxx"})
		}(i)
	}
	wg.Wait()
	if n := len(acksFor("tok")); n != 20 {
		t.Fatalf("lost acks: %d of 20", n)
	}
}

// 4: acks are kept per client token; another session's are never sent.
func TestAcksBoundToToken(t *testing.T) {
	inTemp(t)
	addAcks("old-token", []string{"m-old-0001"})
	f := &fakeRelay{}
	srv := httptest.NewServer(f)
	defer srv.Close()
	s := &session{Relay: srv.URL, ClientToken: "new-token"}
	s.callWithAcks(&proto.Request{Op: proto.OpPing})
	if len(f.calls[0].Ack) != 0 {
		t.Fatalf("another token's acks sent: %v", f.calls[0].Ack)
	}
}

// 5: an empty "acked" (new relay, nothing settled) keeps the ids, for a
// bounded number of tries; a missing key (older relay) drops them.
func TestEmptyAckedKeepsBounded(t *testing.T) {
	inTemp(t)
	addAcks("tok", []string{"m-unset-001"})
	f := &fakeRelay{}
	f.resp = proto.Response{Output: "ok", Acked: []string{}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	s := &session{Relay: srv.URL, ClientToken: "tok"}
	for i := 0; i < maxAckTries; i++ {
		if len(acksFor("tok")) != 1 {
			t.Fatalf("try %d: dropped early", i)
		}
		s.callWithAcks(&proto.Request{Op: proto.OpPing})
	}
	if len(acksFor("tok")) != 0 {
		t.Fatal("must stop after maxAckTries")
	}
}

// Ids that are not safe file names are never written.
func TestUnsafeAckIDIgnored(t *testing.T) {
	inTemp(t)
	addAcks("tok", []string{"../../etc/passwd", "ok-id-000001"})
	if got := acksFor("tok"); len(got) != 1 || got[0] != "ok-id-000001" {
		t.Fatalf("%v", got)
	}
}

func TestReplacedNotShownAsClosed(t *testing.T) {
	var buf bytes.Buffer
	render(&buf, &proto.Response{Closed: true, Output: "[SESSION REPLACED] this session was joined again"})
	if strings.Contains(buf.String(), "[SESSION CLOSED]") || !strings.Contains(buf.String(), "[SESSION REPLACED]") {
		t.Fatalf("replaced must not be shown as closed: %q", buf.String())
	}
	buf.Reset()
	render(&buf, &proto.Response{Closed: true})
	if !strings.Contains(buf.String(), "[SESSION CLOSED]") {
		t.Fatalf("plain close must still say closed: %q", buf.String())
	}
}
