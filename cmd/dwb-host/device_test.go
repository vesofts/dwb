package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

func TestParseIoregUUID(t *testing.T) {
	out := `+-o J314sAP  <class IOPlatformExpertDevice>
    {
      "IOPlatformSerialNumber" = "C02XXXX"
      "IOPlatformUUID" = "1A2B3C4D-0000-1111-2222-333344445555"
    }`
	if got := parseIoregUUID(out); got != "1A2B3C4D-0000-1111-2222-333344445555" {
		t.Fatalf("got %q", got)
	}
	if parseIoregUUID("nothing") != "" {
		t.Fatal("no uuid")
	}
}

func TestParseRegMachineGuid(t *testing.T) {
	out := "\r\nHKEY_LOCAL_MACHINE\\SOFTWARE\\Microsoft\\Cryptography\r\n    MachineGuid    REG_SZ    6f1e2d3c-aaaa-bbbb-cccc-0123456789ab\r\n\r\n"
	if got := parseRegMachineGuid(out); got != "6f1e2d3c-aaaa-bbbb-cccc-0123456789ab" {
		t.Fatalf("got %q", got)
	}
}

func TestDeviceIdentityPerOSUser(t *testing.T) {
	old := machineIDSource
	defer func() { machineIDSource = old }()
	machineIDSource = func() string { return "same-machine" }

	// two OS users: separate homes, so separate keys, but one device id
	homeA, homeB := t.TempDir(), t.TempDir()
	t.Setenv("HOME", homeA)
	t.Setenv("USERPROFILE", homeA)
	idA, keyA, err := loadDeviceIdentity()
	if err != nil {
		t.Fatal(err)
	}
	idA2, keyA2, _ := loadDeviceIdentity()
	if idA != idA2 || !keyA.Equal(keyA2) {
		t.Fatal("the identity must be stable for one OS user")
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(filepath.Join(homeA, ".dwb-host", "device.key"))
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("device key must be private: %v %v", st, err)
		}
	}
	t.Setenv("HOME", homeB)
	t.Setenv("USERPROFILE", homeB)
	idB, keyB, _ := loadDeviceIdentity()
	if idA != idB {
		t.Fatal("OS users of one machine must share the device id")
	}
	if keyA.Equal(keyB) {
		t.Fatal("each OS user keeps its own key")
	}
	if idA != proto.DeviceIDFromRaw("same-machine") {
		t.Fatal("device id is the hashed machine id")
	}

	h := http.Header{}
	proto.SignDevice(h, keyB, idB, "GET", "/v1/host/next", nil, time.Now())
	if p, err := proto.VerifyDevice(h, "GET", "/v1/host/next", nil, time.Now()); err != nil || p.ID != idB {
		t.Fatalf("signed headers must verify: %v", err)
	}
}

func TestDeviceIdentityFallback(t *testing.T) {
	old := machineIDSource
	defer func() { machineIDSource = old }()
	machineIDSource = func() string { return "" }
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	id1, _, err := loadDeviceIdentity()
	id2, _, _ := loadDeviceIdentity()
	if err != nil || !proto.ValidDeviceID(id1) || id1 != id2 {
		t.Fatalf("without an OS machine id a saved random one is used: %q %q %v", id1, id2, err)
	}
}

func TestResumeKeepsSessionUnlessGone(t *testing.T) {
	for code, want := range map[int]string{
		200: resumeOK, 404: resumeExpired, 401: resumeExpired, 410: resumeExpired,
		400: resumeKeep, 402: resumeKeep, 403: resumeKeep, 409: resumeKeep, 426: resumeKeep, 502: resumeKeep,
	} {
		if got := resumeAction(code); got != want {
			t.Errorf("resume %d: %s, want %s", code, got, want)
		}
	}
}

func TestUnreadableIdentityIsAnError(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("permissions")
	}
	old := machineIDSource
	defer func() { machineIDSource = old }()
	machineIDSource = func() string { return "m" }
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".dwb-host")
	os.MkdirAll(dir, 0o700)
	os.WriteFile(filepath.Join(dir, "device.key"), []byte("zz\n"), 0o600)
	if _, _, err := loadDeviceIdentity(); err == nil {
		t.Fatal("a corrupt key must be an error, not a new identity")
	}
	os.Chmod(filepath.Join(dir, "device.key"), 0)
	if _, _, err := loadDeviceIdentity(); err == nil {
		t.Fatal("an unreadable key must be an error, not silently replaced")
	}
}

func TestSignDeviceBindsRequest(t *testing.T) {
	old := machineIDSource
	defer func() { machineIDSource = old }()
	machineIDSource = func() string { return "m" }
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	devMu.Lock()
	devKey = nil
	devMu.Unlock()
	defer func() { devMu.Lock(); devKey = nil; devMu.Unlock() }()

	body := []byte(`{"id":"1"}`)
	req, _ := http.NewRequest("POST", "https://relay.example/ack/dwb/v1/host/reply", bytes.NewReader(body))
	if err := signDevice(req, body); err != nil {
		t.Fatal(err)
	}
	if _, err := proto.VerifyDevice(req.Header, "POST", "/v1/host/reply", body, time.Now()); err != nil {
		t.Fatalf("relay-side check of a prefixed request: %v", err)
	}
	if _, err := proto.VerifyDevice(req.Header, "POST", "/v1/host/close", nil, time.Now()); err == nil {
		t.Fatal("signature must not fit another endpoint")
	}
}
