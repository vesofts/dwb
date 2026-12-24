package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"

	"github.com/vesofts/dwb/internal/proto"
)

func TestReleasePermissionsAndTamper(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dwb-host")
	data := []byte("original build")
	if err := os.WriteFile(path, []byte("original"), 0700); err != nil {
		t.Fatal(err)
	}
	called := false
	probe := func(string) (string, error) { called = true; return "v2", nil }
	if err := installUpdate(path, bytes.NewReader([]byte("tampered")), sha(data), "v2", probe); err == nil || called {
		t.Fatal("unverified candidate reached probe")
	}
	if err := os.Chmod(path, 0777); err != nil {
		t.Fatal(err)
	}
	if err := installUpdate(path, bytes.NewReader(data), sha(data), "v2", probe); err == nil || called {
		t.Fatal("unsafe install permissions accepted")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "original" {
		t.Fatal("original not retained")
	}
	if err := os.Chmod(path, 0700); err != nil {
		t.Fatal(err)
	}
	if err := installUpdate(path, bytes.NewReader(data), sha(data), "v2", probe); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0700 {
		t.Fatal("installation widened permissions")
	}
}
func TestIdleUpdateHint(t *testing.T) {
	oldVersion := version
	defer func() { version = oldVersion }()
	version = "v1.0.0"

	t.Setenv("DWB_NO_UPDATE", "")
	h := idleHost()
	h.relay = defaultRelay
	target := "v1.0.1"
	h.updateTarget.Store(&target)
	hint := func() string {
		req := httptest.NewRequest("GET", "/", nil)
		h.advertiseUpdate(req)
		return req.Header.Get("X-DWB-Auto-Update")
	}
	if hint() != "" {
		t.Error("missing run lock")
	}
	h.runLock = os.Stdin
	if hint() != target {
		t.Fatal("idle session did not advertise")
	}
	done := h.beginOp(proto.OpBash)
	if hint() != "" {
		t.Error("busy host advertised")
	}
	done()
	h.ui.headless = false
	if hint() != "" {
		t.Error("terminal advertised")
	}
	h.ui.headless = true
	h.relay = "http://untrusted.invalid"
	if hint() != "" {
		t.Error("plaintext relay accepted")
	}
	h.relay = defaultRelay
	t.Setenv("DWB_NO_UPDATE", "1")
	if hint() != "" {
		t.Error("disabled update advertised")
	}
}

func TestRelayDownload(t *testing.T) {
	if runtime.GOOS == "windows" || platformName() == "" {
		t.Skip("requires a supported host platform")
	}
	oldVersion := version
	defer func() { version = oldVersion }()
	version = "v1.0.1"
	t.Setenv("DWB_NO_UPDATE", "")
	original := []byte("#!/bin/sh\necho dwb-host v1.0.1\n")
	candidate := []byte("#!/bin/sh\necho dwb-host v1.0.2\n")
	for _, tc := range []struct {
		name    string
		body    []byte
		version string
		ok      bool
	}{
		{"success", candidate, "v1.0.2", true}, {"bad hash", candidate, "v1.0.2", false}, {"wrong version", original, "v1.0.2", false}, {"non executable", []byte("bad format"), "v1.0.2", false}, {"downgrade", candidate, "v1.0.0", false}, {"redirect", candidate, "v1.0.2", false}, {"oversize", candidate, "v1.0.2", false}, {"bad platform", candidate, "v1.0.2", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Chmod(dir, 0700); err != nil {
				t.Fatal(err)
			}
			exe := filepath.Join(dir, "host")
			if err := os.WriteFile(exe, original, 0700); err != nil {
				t.Fatal(err)
			}
			name := "dwb-host-" + platformName()
			digest := sha(tc.body)
			if tc.name == "bad hash" {
				digest = sha(original)
			}
			var downloads atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/base/v1/host/release":
					key := name
					if tc.name == "bad platform" {
						key = "other"
					}
					json.NewEncoder(w).Encode(map[string]any{"version": tc.version, "sha256": map[string]string{key: digest}})
				case "/base/dl/" + name:
					downloads.Add(1)
					if tc.name == "redirect" {
						http.Redirect(w, r, "/other", 302)
						return
					}
					if tc.name == "oversize" {
						w.Header().Set("Content-Length", "134217729")
					}
					w.Write(tc.body)
				default:
					t.Errorf("bad URL: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			h := &host{daemon: true, relay: srv.URL + "/base"}
			for i := 0; i < 2; i++ {
				got, err := h.updateFromRelay(exe, tc.version, srv.Client().Transport)
				if (err == nil) != tc.ok || tc.ok && got != tc.version {
					t.Fatalf("got %s err=%v", got, err)
				}
			}
			if downloads.Load() > 1 {
				t.Fatal("repeated download")
			}
			want := original
			if tc.ok {
				want = candidate
			}
			b, err := os.ReadFile(exe)
			if err != nil || !bytes.Equal(b, want) || len(leftovers(t, dir)) != 0 {
				t.Fatal("old file or cleanup wrong")
			}
		})
	}
}
