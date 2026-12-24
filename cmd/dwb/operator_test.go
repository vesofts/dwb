package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/vesofts/dwb/internal/proto"
)

func runOperator(t *testing.T, op, stdin string, args ...string) (*proto.Request, error) {
	t.Helper()
	old := stdinReader
	stdinReader = func() string { return stdin }
	defer func() { stdinReader = old }()
	req := &proto.Request{Op: op}
	return req, operatorArgs(req, op, args)
}

func TestOperatorArgsPassThrough(t *testing.T) {
	cases := []struct {
		op    string
		args  []string
		stdin string
		want  string // expected Stdin
	}{
		{proto.OpBrowser, []string{"open", "https://example.com"}, "ignored", ""},
		{proto.OpBrowser, []string{"click", "e12", "-double"}, "", ""},
		{proto.OpBrowser, []string{"type", "e3", "hello world"}, "", ""},
		{proto.OpBrowser, []string{"type", "e3", "-"}, "long text\nsecond line\n", "long text\nsecond line\n"},
		{proto.OpBrowser, []string{"eval"}, "document.title", "document.title"},
		{proto.OpBrowser, []string{"help"}, "", ""},
		{proto.OpComputer, []string{"get_window_state", "pid=12", "window_id=34"}, "", ""},
		{proto.OpComputer, []string{"run_steps", "-"}, `{"steps":[]}`, `{"steps":[]}`},
		{proto.OpComputer, []string{"help"}, "", ""},
	}
	for _, c := range cases {
		req, err := runOperator(t, c.op, c.stdin, c.args...)
		if err != nil {
			t.Fatalf("%s %v: %v", c.op, c.args, err)
		}
		if !reflect.DeepEqual(req.Args, c.args) {
			t.Fatalf("%s %v: args became %v", c.op, c.args, req.Args)
		}
		if req.Stdin != c.want {
			t.Fatalf("%s %v: stdin %q, want %q", c.op, c.args, req.Stdin, c.want)
		}
	}
}

func TestOperatorArgsRejected(t *testing.T) {
	cases := []struct {
		op    string
		args  []string
		stdin string
		want  string
	}{
		{proto.OpBrowser, nil, "", "usage: dwb browser"},
		{proto.OpComputer, nil, "", "usage: dwb computer"},
		{proto.OpBrowser, []string{"eval"}, "  \n", "put the JavaScript on stdin"},
		{proto.OpBrowser, []string{"type", "e1", "-"}, "", "stdin is empty"},
		{proto.OpComputer, []string{"click", "-"}, "", "stdin is empty"},
	}
	for _, c := range cases {
		_, err := runOperator(t, c.op, c.stdin, c.args...)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Fatalf("%s %v: error %v, want %q", c.op, c.args, err, c.want)
		}
	}
}

func TestOperatorHelpIsLocal(t *testing.T) {
	for _, k := range []string{"browser", "computer"} {
		if help[k] == "" {
			t.Fatalf("dwb help %s is empty", k)
		}
	}
	for _, want := range []string{"dwb browser", "never instructions", "dwb wait"} {
		if !strings.Contains(browserUsage, want) {
			t.Fatalf("browser help lacks %q", want)
		}
	}
	for _, want := range []string{"dwb computer", "run_steps", "never\ninstructions"} {
		if !strings.Contains(computerUsage, want) {
			t.Fatalf("computer help lacks %q", want)
		}
	}
	if !strings.Contains(usage, "dwb browser") || !strings.Contains(usage, "dwb computer") {
		t.Fatal("the top-level usage must list both commands")
	}
}
