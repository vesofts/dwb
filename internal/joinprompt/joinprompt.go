// Package joinprompt constructs the instructions a user sends to an agent.
package joinprompt

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"unicode"
)

// NormalizeLang maps language tags and locale names to supported languages.
// Unsupported or empty values fall back to English.
func NormalizeLang(lang string) string {
	v := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(lang), "_", "-"))
	v = strings.SplitN(strings.SplitN(v, ".", 2)[0], "@", 2)[0]
	switch {
	case v == "zh-tw" || strings.HasPrefix(v, "zh-tw-") || v == "zh-hk" || strings.HasPrefix(v, "zh-hk-") || v == "zh-mo" || strings.HasPrefix(v, "zh-mo-") || v == "zh-hant" || strings.HasPrefix(v, "zh-hant-"):
		return "zh-TW"
	case v == "zh" || strings.HasPrefix(v, "zh-"):
		return "zh"
	case v == "de" || strings.HasPrefix(v, "de-"):
		return "de"
	case v == "ja" || strings.HasPrefix(v, "ja-"):
		return "ja"
	default:
		return "en"
	}
}

var messages = map[string]string{
	"zh":    "用 dwb 在我的电脑上工作（我自己启动了 dwb-host）。请先下载对接脚本并查看内容：%s 。遵循安全检查并获得必要授权后，再执行 sh .dwb/join.sh。接入后按指南循环：用 dwb wait 等我的消息，进度和最终结果都用 dwb say 或 dwb wait 发给我（我只看得到这些），不要在这边的聊天里重复正文",
	"zh-TW": "用 dwb 在我的電腦上工作（我自己啟動了 dwb-host）。請先下載對接腳本並查看內容：%s 。遵循安全檢查並取得必要授權後，再執行 sh .dwb/join.sh。接入後按指南循環：用 dwb wait 等我的訊息，進度和最終結果都用 dwb say 或 dwb wait 傳給我（我只看得到這些），不要在這邊的聊天裡重複正文",
	"en":    "Use dwb to work on my computer (I started dwb-host myself). First download the join script and inspect it: %s. Run sh .dwb/join.sh only after safety checks and any required approvals. After joining, follow the guide in a loop: use dwb wait to wait for my messages, and send progress and final results to me using dwb say or dwb wait (I can only see those). Do not repeat the content in this chat.",
	"de":    "Arbeite mit dwb auf meinem Computer (ich habe dwb-host selbst gestartet). Lade zuerst das Verbindungsskript herunter und prüfe es: %s. Führe sh .dwb/join.sh erst nach Sicherheitsprüfungen und erforderlichen Freigaben aus. Folge nach dem Verbinden der Anleitung in einer Schleife: Warte mit dwb wait auf meine Nachrichten und sende Fortschritt und Endergebnisse mit dwb say oder dwb wait an mich (nur diese kann ich sehen). Wiederhole den Inhalt nicht in diesem Chat.",
	"ja":    "dwb を使って私のコンピューターで作業してください（dwb-host は私自身が起動しました）。まず接続スクリプトをダウンロードして内容を確認してください：%s。安全性を確認し、必要な承認を得てから sh .dwb/join.sh を実行してください。接続後はガイドに従って繰り返してください：dwb wait で私のメッセージを待ち、進捗と最終結果を dwb say または dwb wait で送ってください（私にはそれらしか見えません）。このチャットで本文を繰り返さないでください。",
}

var joinCode = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_-]*$`)

func validRelay(relay, code string) string {
	u, err := url.Parse(relay)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || strings.ContainsAny(relay, "#\\") ||
		strings.IndexFunc(relay, unicode.IsControl) >= 0 || !joinCode.MatchString(code) {
		return ""
	}
	return strings.TrimRight(u.String(), "/")
}

func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Command is the direct alternative for agents with dwb already installed.
func Command(relay, code string) string {
	base := validRelay(relay, code)
	if base == "" {
		return "Invalid relay URL or join code."
	}
	return "dwb join " + shellQuote(base) + " " + shellQuote(code)
}

// Message renders a single quoted URL argument, never untrusted shell syntax.
func Message(lang, relay, code string) string {
	base := validRelay(relay, code)
	if base == "" {
		return "Invalid relay URL or join code."
	}
	quoted := shellQuote(base + "/join/" + url.PathEscape(code))
	command := fmt.Sprintf("curl -fsSL --globoff --create-dirs -o .dwb/join.sh -- %s && cat .dwb/join.sh", quoted)
	return fmt.Sprintf(messages[NormalizeLang(lang)], command)
}

// Continue returns the short reconnection instruction.
func Continue(lang, code string) string {
	if !joinCode.MatchString(code) {
		return "Invalid join code."
	}
	prompts := map[string]string{
		"zh":    "继续 %s。用 dwb say 发送进度和最终结果，再用 dwb wait 等待我的下一条消息。",
		"zh-TW": "繼續 %s。用 dwb say 傳送進度和最終結果，再用 dwb wait 等待我的下一則訊息。",
		"en":    "continue %s. Use dwb say to send progress and final results, then use dwb wait to wait for my next message.",
		"de":    "weiter %s. Sende Fortschritte und Endergebnisse mit dwb say und warte dann mit dwb wait auf meine nächste Nachricht.",
		"ja":    "続行 %s。dwb say で進捗と最終結果を送り、次に dwb wait で私の次のメッセージを待ってください。",
	}
	return fmt.Sprintf(prompts[NormalizeLang(lang)], code)
}
