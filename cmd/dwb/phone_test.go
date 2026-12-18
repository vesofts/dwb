package main

import (
	"reflect"
	"strings"
	"testing"

	"github.com/vesofts/dwb/internal/proto"
)

func runPhone(t *testing.T, stdin string, args ...string) (*proto.Request, error) {
	t.Helper()
	old := stdinReader
	stdinReader = func() string { return stdin }
	defer func() { stdinReader = old }()
	req := &proto.Request{Op: proto.OpPhone, Args: args}
	return req, phoneArgs(req, args)
}

func TestPhoneArgsAccepted(t *testing.T) {
	cases := []struct {
		args  []string
		stdin string
		want  []string
	}{
		{[]string{"help"}, "", []string{"help"}},
		{[]string{"ui"}, "", []string{"ui"}},
		{[]string{"tap", "0", "999"}, "", []string{"tap", "0", "999"}},
		{[]string{"swipe", "1", "2", "3", "4", "300"}, "", []string{"swipe", "1", "2", "3", "4", "300"}},
		{[]string{"key", "home"}, "", []string{"key", "home"}},
		{[]string{"open", "com.example.app"}, "", []string{"open", "com.example.app"}},
		{[]string{"memory", "read", "coffee", "order"}, "", []string{"memory", "read", "coffee order"}},
		{[]string{"memory", "write", "fact", `{"content":"c","quote":"q"}`}, "",
			[]string{"memory", "write", "fact", `{"content":"c","quote":"q"}`}},
		{[]string{"memory", "write", "preference"}, " {\"content\":\"c\",\"quote\":\"q\"}\n",
			[]string{"memory", "write", "preference", `{"content":"c","quote":"q"}`}},
		{[]string{"memory", "delete", `{"id":"m1","quote":"forget it"}`}, "",
			[]string{"memory", "delete", `{"id":"m1","quote":"forget it"}`}},
	}
	for _, c := range cases {
		req, err := runPhone(t, c.stdin, c.args...)
		if err != nil {
			t.Errorf("%v: unexpected error %v", c.args, err)
			continue
		}
		if !reflect.DeepEqual(req.Args, c.want) {
			t.Errorf("%v: args %q, want %q", c.args, req.Args, c.want)
		}
		if req.Stdin != "" {
			t.Errorf("%v: stdin should not be forwarded, got %q", c.args, req.Stdin)
		}
	}
}

func TestPhoneArgsRejected(t *testing.T) {
	cases := []struct {
		args  []string
		stdin string
		msg   string
	}{
		{[]string{"tap", "1000", "5"}, "", "0-999"},
		{[]string{"tap", "-1", "5"}, "", "0-999"},
		{[]string{"swipe", "1", "2", "3", "1200"}, "", "0-999"},
		{[]string{"swipe", "1", "2", "3", "4", "0"}, "", "ms"},
		{[]string{"help", "x"}, "", "no arguments"},
		{[]string{"open", "notapackage"}, "", "open <package>"},
		{[]string{"device", "unlock"}, "", "unknown tool"},
		{[]string{"memory", "list"}, "", "memory read"},
		{[]string{"memory", "read"}, "", "read <words>"},
		{[]string{"memory", "write", "mykey", "value"}, "", "unknown kind"},
		{[]string{"memory", "write", "fact", "plain text"}, "", "not a JSON object"},
		{[]string{"memory", "write", "fact", `{"content":"c"}`}, "", "quote"},
		{[]string{"memory", "write", "fact"}, "", "empty JSON"},
		{[]string{"memory", "delete", "m1"}, "", "not a JSON object"},
		{[]string{"memory", "delete", `{"id":"m1"}`}, "", "quote"},
		{[]string{"memory", "delete", `{"quote":"q"}`}, "", `"id"`},
	}
	for _, c := range cases {
		_, err := runPhone(t, c.stdin, c.args...)
		if err == nil || !strings.Contains(err.Error(), c.msg) {
			t.Errorf("%v: error %v, want it to mention %q", c.args, err, c.msg)
		}
	}
}

func TestPhoneUsageMatchesMikaContract(t *testing.T) {
	for _, s := range []string{"dwb phone help", "0-999", "memory read <words>",
		"fact|preference|procedure", `"quote"`, `memory delete '{"id"`} {
		if !strings.Contains(phoneUsage, s) {
			t.Errorf("phone usage missing %q", s)
		}
	}
	for _, s := range []string{"memory list", "<key> <value>", "dwb phone device"} {
		if strings.Contains(phoneUsage, s) {
			t.Errorf("phone usage still advertises %q", s)
		}
	}
}
