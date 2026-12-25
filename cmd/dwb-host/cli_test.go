package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func captureHostCLIOutput(t *testing.T, target **os.File, run func()) string {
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

func assertHostCurrentKeyExample(t *testing.T, out string) {
	t.Helper()
	if !strings.Contains(out, "dwbk_") {
		t.Fatalf("missing current account-key prefix in %q", out)
	}
	if strings.Contains(strings.ReplaceAll(out, "dwbk_", ""), "w"+"bk_") {
		t.Fatalf("contains legacy account-key prefix in %q", out)
	}
}

func TestRunHostMCPMissingKeyUsesCurrentPrefix(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("DWB_KEY", "")
	var code int
	out := captureHostCLIOutput(t, &os.Stderr, func() { code = runHostMCP(nil) })
	if code != 2 {
		t.Fatalf("runHostMCP code = %d, want 2", code)
	}
	assertHostCurrentKeyExample(t, out)
}

func TestRunHostSetupAgentNoKeyUsesCurrentPrefix(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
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
	out := captureHostCLIOutput(t, &os.Stdout, func() {
		code = runHostSetupAgent([]string{"-relay", srv.URL})
	})
	if code != 0 {
		t.Fatalf("runHostSetupAgent code = %d, want 0", code)
	}
	assertHostCurrentKeyExample(t, out)
}
