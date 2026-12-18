package main

import (
	"strings"
	"testing"

	"github.com/vesofts/dwb/internal/joinprompt"
)

func TestStartJoinMessageLanguage(t *testing.T) {
	old := lang
	lang = "de"
	t.Cleanup(func() { lang = old })
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"legacy", []string{"dir", "name", "group", "mode"}, "de"},
		{"empty", []string{"dir", "name", "group", "mode", ""}, "de"},
		{"explicit", []string{"dir", "name", "group", "mode", "zh-TW"}, "zh-TW"},
		{"unsupported", []string{"dir", "name", "group", "mode", "fr"}, "en"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := startJoinMessage(tc.args, "https://relay", "code"), joinprompt.Message(tc.want, "https://relay", "code"); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
			if lang != "de" {
				t.Fatal("daemon language was mutated")
			}
		})
	}
	if joinMessage("https://relay", "code") != joinprompt.Message("de", "https://relay", "code") {
		t.Fatal("host did not use current language")
	}
}

func TestJoinMessageAgentOutputLoop(t *testing.T) {
	old := lang
	lang = "zh"
	t.Cleanup(func() { lang = old })
	m := joinMessage("https://r.example", "abc123")
	for _, want := range []string{
		"https://r.example/join/abc123' && cat .dwb/join.sh",
		"sh .dwb/join.sh",
		"dwb wait 等我的消息",
		"进度和最终结果都用 dwb say 或 dwb wait 发给我",
		"不要在这边的聊天里重复正文",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("joinMessage missing %q:\n%s", want, m)
		}
	}
}
