package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func captureDWBOutput(t *testing.T, target **os.File, run func()) string {
	t.Helper()
	old := *target
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	*target = w
	defer func() { *target = old }()
	run()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	return string(out)
}

func assertCurrentKeyExample(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(out, "dwbk_") {
		t.Fatalf("missing current account-key prefix in %q", out)
	}
	if strings.Contains(strings.ReplaceAll(out, "dwbk_", ""), "w"+"bk_") {
		t.Fatalf("contains legacy account-key prefix in %q", out)
	}
}

func TestRunMCPMissingKeyUsesCurrentPrefix(t *testing.T) {
	t.Setenv("DWB_KEY", "")
	t.Setenv("DWB_RELAY", "")
	t.Chdir(t.TempDir())
	var code int
	out := captureDWBOutput(t, &os.Stderr, func() { code = runMCP(nil) })
	if code != 2 {
		t.Fatalf("runMCP code = %d, want 2", code)
	}
	assertCurrentKeyExample(t, out)
}

func TestRunSetupNoKeyUsesCurrentPrefix(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	t.Setenv("DWB_KEY", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/mcp-skill.md" {
			http.NotFound(w, r)
			return
		}
		_, _ = io.WriteString(w, "# test skill\n")
	}))
	defer srv.Close()

	var code int
	out := captureDWBOutput(t, &os.Stdout, func() { code = runSetup([]string{"--relay", srv.URL}) })
	if code != 0 {
		t.Fatalf("runSetup code = %d, want 0", code)
	}
	assertCurrentKeyExample(t, out)
}
