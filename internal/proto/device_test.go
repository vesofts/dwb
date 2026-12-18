package proto

import (
	"crypto/ed25519"
	"net/http"
	"strings"
	"testing"
	"time"
)

func testKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func TestDeviceIDFromRaw(t *testing.T) {
	a := DeviceIDFromRaw("  ABCDEF-1234 ")
	if a != DeviceIDFromRaw("abcdef-1234") {
		t.Fatal("device id must ignore case and surrounding space")
	}
	if !ValidDeviceID(a) || strings.Contains(a, "abcdef") {
		t.Fatalf("device id must be a hash, got %q", a)
	}
	if a == DeviceIDFromRaw("abcdef-1235") {
		t.Fatal("different machines must get different ids")
	}
	if DeviceIDFromRaw("") != "" {
		t.Fatal("no raw id, no device id")
	}
}

func TestHostEndpoint(t *testing.T) {
	if HostEndpoint("/ack/dwb/v1/host/next") != "/v1/host/next" || HostEndpoint("/v1/host/reply") != "/v1/host/reply" {
		t.Fatal("endpoint must ignore a path prefix")
	}
}

func TestDeviceProofBindsRequest(t *testing.T) {
	priv, now := testKey(t), time.Now()
	id := DeviceIDFromRaw("machine-1")
	body := []byte(`{"id":"1","output":"ok"}`)
	h := http.Header{}
	SignDevice(h, priv, id, "POST", "https://relay/ack/dwb/v1/host/reply", body, now)

	p, err := VerifyDevice(h, "POST", "/v1/host/reply", body, now.Add(time.Minute))
	if err != nil || p == nil || p.ID != id || p.Key != h.Get(HdrDeviceKey) || p.Nonce == "" {
		t.Fatalf("valid proof rejected: %v %+v", err, p)
	}
	for name, check := range map[string]func() error{
		"other path":   func() error { _, err := VerifyDevice(h, "POST", "/v1/host/close", body, now); return err },
		"other method": func() error { _, err := VerifyDevice(h, "GET", "/v1/host/reply", body, now); return err },
		"other body":   func() error { _, err := VerifyDevice(h, "POST", "/v1/host/reply", []byte(`{}`), now); return err },
		"stale": func() error {
			_, err := VerifyDevice(h, "POST", "/v1/host/reply", body, now.Add(DeviceSkew+time.Minute))
			return err
		},
		"other nonce": func() error {
			h2 := h.Clone()
			h2.Set(HdrDeviceNonce, RandHex(16))
			_, err := VerifyDevice(h2, "POST", "/v1/host/reply", body, now)
			return err
		},
		"other id": func() error {
			h2 := h.Clone()
			h2.Set(HdrDeviceID, DeviceIDFromRaw("machine-2"))
			_, err := VerifyDevice(h2, "POST", "/v1/host/reply", body, now)
			return err
		},
		"other key": func() error {
			h2 := http.Header{}
			SignDevice(h2, testKey(t), id, "POST", "/v1/host/reply", body, now)
			h2.Set(HdrDeviceKey, h.Get(HdrDeviceKey))
			_, err := VerifyDevice(h2, "POST", "/v1/host/reply", body, now)
			return err
		},
	} {
		if check() == nil {
			t.Errorf("%s: must be rejected", name)
		}
	}
	h3 := http.Header{}
	SignDevice(h3, priv, id, "POST", "/v1/host/reply", body, now)
	if h3.Get(HdrDeviceNonce) == h.Get(HdrDeviceNonce) {
		t.Fatal("every signature gets a fresh nonce")
	}
}

func TestDeviceProofAbsentOrMalformed(t *testing.T) {
	if p, err := VerifyDevice(http.Header{}, "POST", "/v1/host/register", nil, time.Now()); p != nil || err != nil {
		t.Fatalf("no headers means an old client: %+v %v", p, err)
	}
	h := http.Header{}
	h.Set(HdrDeviceID, "not-hex")
	if _, err := VerifyDevice(h, "POST", "/v1/host/register", nil, time.Now()); err == nil {
		t.Fatal("partial or malformed proof must be rejected, not treated as an old client")
	}
}
