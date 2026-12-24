package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestKeyID(t *testing.T) {
	a, b := keyID("account-a-key"), keyID("account-b-key")
	if a == b {
		t.Fatal("different keys must have different fingerprints")
	}
	if a != keyID("account-a-key") {
		t.Fatal("fingerprint must be stable")
	}
	if len(a) != 16 || strings.Contains(a, "account") {
		t.Fatalf("unexpected fingerprint %q", a)
	}
}

// The app decides whether to adopt a running engine from this field: it has to
// identify the account, and it must never carry the key itself.
func TestEngineStatusReportsAccountFingerprint(t *testing.T) {
	h := &host{key: "secret-key-of-gc", relay: "https://relay.example", eng: newEngineState()}
	rec := httptest.NewRecorder()
	h.engineStatus(rec, httptest.NewRequest("GET", "/status", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "secret-key-of-gc") {
		t.Fatalf("status leaks the account key: %s", rec.Body.String())
	}
	var got struct {
		KeyID string `json:"key_id"`
		Relay string `json:"relay"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.KeyID != keyID("secret-key-of-gc") || got.Relay != "https://relay.example" {
		t.Fatalf("got %+v", got)
	}
}
