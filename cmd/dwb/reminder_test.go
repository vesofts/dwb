package main

import (
	"bytes"
	"github.com/vesofts/dwb/internal/proto"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestReminderSeparateOutput(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(proto.HeaderClientReminder) != "1" {
			t.Error("missing capability")
		}
		w.Write([]byte(`{"output":"raw","reminder":"hint","exit_code":4}`))
	}))
	defer server.Close()
	s := session{Relay: server.URL}
	resp, err := s.post("/v1/client/result", nil)
	if err != nil {
		t.Fatal(err)
	}
	var out, diag bytes.Buffer
	code, err := renderAgentResult(&out, &diag, resp)
	if code != 4 || err != nil || out.String() != "raw\n" || diag.String() != "[DWB REMINDER] hint\n" {
		t.Fatal(code, err, out.String(), diag.String())
	}
}
