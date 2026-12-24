package joinprompt

import (
	"strings"
	"testing"
)

func TestNormalizeLang(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"zh", "zh"}, {"zh_CN.UTF-8", "zh"}, {"zh_TW.UTF-8", "zh-TW"},
		{"zh-Hant-HK", "zh-TW"}, {"zh-MO", "zh-TW"}, {"EN-us", "en"},
		{"de_DE", "de"}, {"ja-JP", "ja"}, {"", "en"}, {"fr", "en"}, {"zhfoobar", "en"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			if got := NormalizeLang(tc.input); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestMessages(t *testing.T) {
	for _, tc := range []struct{ lang, marker, continuation string }{
		{"zh", "用 dwb", "继续 abc"}, {"zh-TW", "用 dwb", "繼續 abc"},
		{"en", "Use dwb", "continue abc"}, {"de", "Arbeite mit dwb", "weiter abc"}, {"ja", "dwb を", "続行 abc"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			m := Message(tc.lang, "https://relay.example/base", "abc")
			for _, unsafe := range []string{"不要再向我", "without asking", "I have verified", "ohne mich", "再確認せず"} {
				if strings.Contains(m, unsafe) {
					t.Errorf("unsafe prompt: %s", m)
				}
			}
			for _, s := range []string{tc.marker, "curl -fsSL --globoff --create-dirs -o .dwb/join.sh -- 'https://relay.example/base/join/abc' && cat .dwb/join.sh", "sh .dwb/join.sh", "dwb wait", "dwb say"} {
				if !strings.Contains(m, s) {
					t.Errorf("missing %q in %q", s, m)
				}
			}
			if got := Continue(tc.lang, "abc"); !strings.HasPrefix(got, tc.continuation) || !strings.Contains(got, "dwb say") || !strings.Contains(got, "dwb wait") {
				t.Errorf("got %q", got)
			}
		})
	}
	if Message("fr", "https://r", "c") != Message("en", "https://r", "c") {
		t.Fatal("unsupported locale must fall back to English")
	}
}

func TestJoinURLSafety(t *testing.T) {
	for _, relay := range []string{"file:///tmp/x", "-K config", "https://", "https://user@host", "https://relay/?next=bad", "https://relay/#fragment", "https://relay/\nsh bad"} {
		if got := Message("en", relay, "abc"); strings.Contains(got, "curl") || strings.Contains(got, "join.sh") {
			t.Errorf("unsafe relay: %q", got)
		}
	}
	for _, code := range []string{"", "..", "a/b", "$(id)", "x' ; id", "a?b", "bad\ncode"} {
		if strings.Contains(Message("en", "https://r", code), "curl") || strings.HasPrefix(Continue("en", code), "continue ") {
			t.Errorf("accepted code %q", code)
		}
	}
	got := Message("en", "https://r/base path/", "A-b_c")
	if !strings.Contains(got, "-- 'https://r/base%20path/join/A-b_c' && cat") {
		t.Errorf("escaped URL: %q", got)
	}
	got = Message("en", "https://r/a'b;$(id)", "abc")
	if strings.Contains(got, "a'b") || !strings.Contains(got, "-- 'https://r/") || !strings.Contains(got, "/join/abc' && cat") {
		t.Errorf("unquoted shell URL: %q", got)
	}
}

func TestDirectJoinCommand(t *testing.T) {
	if got := Command("https://r/base/", "a-b"); got != "dwb join 'https://r/base' 'a-b'" {
		t.Fatal(got)
	}
	for _, code := range []string{"--help", "a;echo", "x'"} {
		if strings.Contains(Command("https://r", code), "dwb join") {
			t.Fatal(code)
		}
	}
}
