package main

// Terminal messages in the user's language. English text is the key: a
// message without a translation is shown in English. The language comes from
// -lang, DWB_LANG, or the locale (LC_ALL, LC_MESSAGES, LANG).

import (
	"os"
	"strings"
)

var lang = detectLang("")

func detectLang(flagVal string) string {
	for _, v := range []string{flagVal, os.Getenv("DWB_LANG"), os.Getenv("LC_ALL"), os.Getenv("LC_MESSAGES"), os.Getenv("LANG")} {
		v = strings.ToLower(strings.ReplaceAll(v, "_", "-"))
		switch {
		case v == "":
			continue
		case strings.HasPrefix(v, "zh-tw"), strings.HasPrefix(v, "zh-hk"), strings.HasPrefix(v, "zh-hant"):
			return "zh-TW"
		case strings.HasPrefix(v, "zh"):
			return "zh"
		case strings.HasPrefix(v, "de"):
			return "de"
		case strings.HasPrefix(v, "ja"):
			return "ja"
		case strings.HasPrefix(v, "en"), v == "c", v == "posix":
			return "en"
		}
	}
	return "en"
}

// L returns the translation of an English message (a format string stays one).
func L(s string) string {
	if lang == "en" {
		return s
	}
	if m, ok := messages[s]; ok {
		if t := m[lang]; t != "" {
			return t
		}
	}
	return s
}

func init() {
	for k, v := range map[string]map[string]string{
		"dwb-host %s is available (you have %s). Update: curl -fsSL %s/install.sh | sh": {"zh": "dwb-host 有新版本 %s（当前 %s）。更新：curl -fsSL %s/install.sh | sh", "zh-TW": "dwb-host 有新版本 %s（目前 %s）。更新：curl -fsSL %s/install.sh | sh", "de": "dwb-host %s ist verfügbar (du hast %s). Aktualisieren: curl -fsSL %s/install.sh | sh", "ja": "dwb-host %s が利用可能です（現在 %s）。更新: curl -fsSL %s/install.sh | sh"},
		"Updating dwb-host %s → %s …":                                                   {"zh": "正在更新 dwb-host %s → %s …", "zh-TW": "正在更新 dwb-host %s → %s …", "de": "dwb-host wird aktualisiert %s → %s …", "ja": "dwb-host を更新中 %s → %s …"},
		"dwb-host was updated to %s but reports %s; not updating again this run.":       {"zh": "dwb-host 已更新到 %s，但报告的版本是 %s；本次运行不再更新。", "zh-TW": "dwb-host 已更新至 %s，但回報的版本是 %s；本次執行不再更新。", "de": "dwb-host wurde auf %s aktualisiert, meldet aber %s; in diesem Lauf kein weiteres Update.", "ja": "dwb-host を %s に更新しましたが、報告されたバージョンは %s です。今回の実行では再更新しません。"},
		"The update could not be verified and was skipped.":                             {"zh": "更新包校验失败，已跳过更新。", "zh-TW": "更新包驗證失敗，已略過更新。", "de": "Das Update konnte nicht verifiziert werden und wurde übersprungen.", "ja": "更新を検証できなかったためスキップしました。"},
		"the cloud agent is not connected right now. On the agent side send: ":          {"zh": "云端 agent 当前没有连接。请到 agent 那边发送：", "zh-TW": "雲端 agent 目前沒有連線。請到 agent 那邊發送：", "de": "Der Cloud-Agent ist gerade nicht verbunden. Sende beim Agenten: ", "ja": "クラウドのエージェントは現在未接続です。エージェント側で次を送信してください: "},
		" (or start a new session: dwb-host -new)":                                      {"zh": "（或新建会话：dwb-host -new）", "zh-TW": "（或建立新會話：dwb-host -new）", "de": " (oder neue Sitzung starten: dwb-host -new)", "ja": "（または新規セッション: dwb-host -new）"},
		"Connected to %s": {"zh": "已连接到 %s", "zh-TW": "已連線到 %s", "de": "Verbunden mit %s", "ja": "%s に接続しました"},
		"account: %s":     {"zh": "账号：%s", "zh-TW": "帳號：%s", "de": "Konto: %s", "ja": "アカウント: %s"},
		"web console: %s": {"zh": "网页控制台：%s", "zh-TW": "網頁控制台：%s", "de": "Web-Konsole: %s", "ja": "Web コンソール: %s"},
		"none (started without -key: it will NOT show in your web account)":                               {"zh": "无（没有带 -key 启动：这个会话不会出现在你的网页账号里）", "zh-TW": "無（未帶 -key 啟動：這個會話不會出現在你的網頁帳號裡）", "de": "keines (ohne -key gestartet: erscheint NICHT in deinem Web-Konto)", "ja": "なし（-key なしで起動：Web アカウントには表示されません）"},
		"cannot reach the relay: %v":                                                                      {"zh": "无法连接中继：%v", "zh-TW": "無法連線中繼：%v", "de": "Relay nicht erreichbar: %v", "ja": "リレーに接続できません: %v"},
		"relay reachable (HTTP %d, %d ms)":                                                                {"zh": "中继可以连接（HTTP %d，%d 毫秒）", "zh-TW": "中繼可以連線（HTTP %d，%d 毫秒）", "de": "Relay erreichbar (HTTP %d, %d ms)", "ja": "リレーに接続できます（HTTP %d、%d ms）"},
		"latest dwb-host version: %s (yours: %s)":                                                         {"zh": "dwb-host 最新版本：%s（你的：%s）", "zh-TW": "dwb-host 最新版本：%s（你的：%s）", "de": "Neueste dwb-host-Version: %s (deine: %s)", "ja": "dwb-host の最新バージョン: %s（現在: %s）"},
		"no account key: sessions will not appear in a web account (use -key <key from the web console>)": {"zh": "没有账号 key：会话不会出现在网页账号里（用 -key <网页控制台里的 key>）", "zh-TW": "沒有帳號 key：會話不會出現在網頁帳號裡（用 -key <網頁控制台裡的 key>）", "de": "Kein Konto-Key: Sitzungen erscheinen nicht in einem Web-Konto (-key <Key aus der Web-Konsole>)", "ja": "アカウントキーがありません。セッションは Web アカウントに表示されません（-key <Web コンソールのキー>）"},
		"could not check the key: %v":                                                                     {"zh": "无法检查 key：%v", "zh-TW": "無法檢查 key：%v", "de": "Key konnte nicht geprüft werden: %v", "ja": "キーを確認できません: %v"},
		"account key accepted: %s":                                                                        {"zh": "账号 key 有效：%s", "zh-TW": "帳號 key 有效：%s", "de": "Konto-Key akzeptiert: %s", "ja": "アカウントキーが有効です: %s"},
		"account key rejected: %s":                                                                        {"zh": "账号 key 被拒绝：%s", "zh-TW": "帳號 key 被拒絕：%s", "de": "Konto-Key abgelehnt: %s", "ja": "アカウントキーが拒否されました: %s"},
		"Updated; restarting.":                                                                            {"zh": "已更新，正在重新启动。", "zh-TW": "已更新，正在重新啟動。", "de": "Aktualisiert; Neustart.", "ja": "更新しました。再起動します。"},
	} {
		messages[k] = v
	}
}

var messages = map[string]map[string]string{
	"Could not reach the relay to resume: ":                                {"zh": "无法连接中继，不能恢复会话：", "zh-TW": "無法連線中繼，不能恢復會話：", "de": "Relay nicht erreichbar, Sitzung kann nicht fortgesetzt werden: ", "ja": "リレーに接続できず、セッションを再開できません: "},
	"Saved session %s has expired; starting a new one.":                    {"zh": "已保存的会话 %s 已失效，将新建会话。", "zh-TW": "已儲存的會話 %s 已失效，將建立新會話。", "de": "Die gespeicherte Sitzung %s ist abgelaufen; es wird eine neue gestartet.", "ja": "保存済みのセッション %s は無効になったため、新しく開始します。"},
	"the agent can continue where it left off, no new pairing code needed": {"zh": "agent 可以接着上次继续，不需要新的配对码", "zh-TW": "agent 可以接續上次繼續，不需要新的配對碼", "de": "Der Agent kann nahtlos weitermachen, kein neuer Kopplungscode nötig", "ja": "エージェントは前回の続きから再開できます。新しいペアリングコードは不要です"},
	"not joined yet; send this to the agent:":                              {"zh": "agent 尚未接入，把下面这句话发给它：", "zh-TW": "agent 尚未接入，把下面這句話發給它：", "de": "Noch kein Agent verbunden; sende dies an den Agenten:", "ja": "エージェントがまだ接続していません。次の文を送ってください:"},
	"new session: dwb-host -new · end this one: /end":                      {"zh": "新建会话：dwb-host -new · 结束本会话：/end", "zh-TW": "新建會話：dwb-host -new · 結束本會話：/end", "de": "neue Sitzung: dwb-host -new · diese beenden: /end", "ja": "新規セッション: dwb-host -new ・ 終了: /end"},
	"resumed session":         {"zh": "已恢复会话", "zh-TW": "已恢復會話", "de": "Sitzung fortgesetzt", "ja": "セッションを再開"},
	"new session":             {"zh": "新会话", "zh-TW": "新會話", "de": "neue Sitzung", "ja": "新規セッション"},
	"Send this to the agent:": {"zh": "把这句话发给你的云端 agent：", "zh-TW": "把這句話發給你的雲端 agent：", "de": "Sende dies an deinen Cloud-Agenten:", "ja": "クラウドのエージェントに次の文を送ってください:"},
	"Or with dwb installed:":  {"zh": "或者已安装 dwb 时：", "zh-TW": "或者已安裝 dwb 時：", "de": "Oder mit installiertem dwb:", "ja": "dwb がインストール済みの場合:"},
	"[dwb-host] the relay refused a new session: %s\n":                                                  {"zh": "[dwb-host] 中继拒绝创建新会话：%s\n", "zh-TW": "[dwb-host] 中繼拒絕建立新會話：%s\n", "de": "[dwb-host] Das Relay hat eine neue Sitzung abgelehnt: %s\n", "ja": "[dwb-host] リレーが新しいセッションを拒否しました: %s\n"},
	"\n[dwb-host] detached. The session is kept; run dwb-host again to resume it (-new for a new one).": {"zh": "\n[dwb-host] 已分离。会话会保留，再次运行 dwb-host 即可恢复（-new 新建会话）。", "zh-TW": "\n[dwb-host] 已分離。會話會保留，再次執行 dwb-host 即可恢復（-new 建立新會話）。", "de": "\n[dwb-host] Getrennt. Die Sitzung bleibt erhalten; starte dwb-host erneut, um fortzufahren (-new für eine neue).", "ja": "\n[dwb-host] 切断しました。セッションは保持されます。dwb-host を再実行すると再開できます（-new で新規）。"},
	"\n[dwb-host] session ended":         {"zh": "\n[dwb-host] 会话已结束", "zh-TW": "\n[dwb-host] 會話已結束", "de": "\n[dwb-host] Sitzung beendet", "ja": "\n[dwb-host] セッションを終了しました"},
	"Relay unreachable, reconnecting… (": {"zh": "无法连接中继，正在重连…（", "zh-TW": "無法連線中繼，正在重新連線…（", "de": "Relay nicht erreichbar, Verbindung wird neu aufgebaut… (", "ja": "リレーに接続できません。再接続中…（"},
	"Reconnected":                        {"zh": "已重新连接", "zh-TW": "已重新連線", "de": "Wieder verbunden", "ja": "再接続しました"},
	"Relay returned ":                    {"zh": "中继返回 ", "zh-TW": "中繼回傳 ", "de": "Relay antwortete mit ", "ja": "リレーの応答: "},
	", reconnecting…":                    {"zh": "，正在重连…", "zh-TW": "，正在重新連線…", "de": ", Verbindung wird neu aufgebaut…", "ja": "。再接続中…"},
	"[dwb-host] the session was ended (in the web console, by the agent, or by plan limits). Run dwb-host again for a new one.": {"zh": "[dwb-host] 会话已结束（在网页控制台、由 agent，或因套餐限制）。再次运行 dwb-host 可新建会话。", "zh-TW": "[dwb-host] 會話已結束（在網頁控制台、由 agent，或因方案限制）。再次執行 dwb-host 可建立新會話。", "de": "[dwb-host] Die Sitzung wurde beendet (in der Web-Konsole, vom Agenten oder durch Tarifgrenzen). Starte dwb-host erneut für eine neue.", "ja": "[dwb-host] セッションは終了しました（Web コンソール、エージェント、またはプラン上限による）。dwb-host を再実行して新規開始してください。"},
	"from the web console":               {"zh": "来自网页控制台", "zh-TW": "來自網頁控制台", "de": "aus der Web-Konsole", "ja": "Web コンソールから"},
	"sent to the agent as a steer":       {"zh": "已作为插话发送给 agent", "zh-TW": "已作為插話發送給 agent", "de": "als Zwischenruf an den Agenten gesendet", "ja": "割り込みとしてエージェントに送信しました"},
	"Interrupted":                        {"zh": "已中断", "zh-TW": "已中斷", "de": "Unterbrochen", "ja": "中断しました"},
	" · told the agent to stop and wait": {"zh": " · 已通知 agent 停下并等待", "zh-TW": " · 已通知 agent 停下並等待", "de": " · Agent angewiesen, anzuhalten und zu warten", "ja": " ・ エージェントに停止して待機するよう伝えました"},
	"Press ctrl+c again to detach (run dwb-host again to resume; /end ends the session)":                         {"zh": "再按一次 ctrl+c 分离（再次运行 dwb-host 可恢复；/end 结束会话）", "zh-TW": "再按一次 ctrl+c 分離（再次執行 dwb-host 可恢復；/end 結束會話）", "de": "Drücke erneut Strg+C zum Trennen (dwb-host erneut starten zum Fortsetzen; /end beendet die Sitzung)", "ja": "もう一度 ctrl+c で切断（dwb-host 再実行で再開、/end で終了）"},
	"The cloud agent is not connected; your message will be delivered when it returns. On the agent side send: ": {"zh": "云端 agent 当前没有连接，这条消息会在它回来后送达。请到 agent 那边发送：", "zh-TW": "雲端 agent 目前沒有連線，這則訊息會在它回來後送達。請到 agent 那邊發送：", "de": "Der Cloud-Agent ist nicht verbunden; deine Nachricht wird zugestellt, sobald er zurück ist. Sende beim Agenten: ", "ja": "クラウドのエージェントが未接続です。戻り次第メッセージが届きます。エージェント側で次を送信してください: "},
	"continue ": {"zh": "继续 ", "zh-TW": "繼續 ", "de": "weiter ", "ja": "続行 "},
	"usage: /feedback <your request or problem>":                                          {"zh": "用法：/feedback <你的建议或遇到的问题>", "zh-TW": "用法：/feedback <你的建議或遇到的問題>", "de": "Verwendung: /feedback <dein Wunsch oder Problem>", "ja": "使い方: /feedback <ご要望や問題>"},
	"Thanks, feedback sent. You can follow its status under Feedback in the web console.": {"zh": "感谢反馈，已提交，处理进度可在网页控制台的「反馈」里查看", "zh-TW": "感謝回饋，已提交，處理進度可在網頁控制台的「回饋」裡查看", "de": "Danke, das Feedback wurde gesendet. Den Status siehst du in der Web-Konsole unter Feedback.", "ja": "フィードバックを送信しました。進捗は Web コンソールの「フィードバック」で確認できます。"},
	"Feedback could not be sent, please try again later.":                                 {"zh": "反馈提交失败，请稍后再试", "zh-TW": "回饋提交失敗，請稍後再試", "de": "Feedback konnte nicht gesendet werden, bitte später erneut versuchen.", "ja": "フィードバックを送信できませんでした。後でもう一度お試しください。"},
	"Permissions (":                                           {"zh": "权限模式（", "zh-TW": "權限模式（", "de": "Berechtigungen (", "ja": "権限モード（"},
	" — or answer in the web console":                         {"zh": " — 或在网页控制台里回答", "zh-TW": " — 或在網頁控制台裡回答", "de": " — oder in der Web-Konsole antworten", "ja": " — または Web コンソールで回答"},
	"no saved sessions":                                       {"zh": "没有已保存的会话", "zh-TW": "沒有已儲存的會話", "de": "keine gespeicherten Sitzungen", "ja": "保存済みセッションはありません"},
	"no saved sessions in this folder":                        {"zh": "这个目录下没有已保存的会话", "zh-TW": "這個目錄下沒有已儲存的會話", "de": "keine gespeicherten Sitzungen in diesem Ordner", "ja": "このフォルダーに保存済みセッションはありません"},
	"(%d session(s) of other folders: dwb-host -list -all)\n": {"zh": "（其他目录还有 %d 个会话：dwb-host -list -all）\n", "zh-TW": "（其他目錄還有 %d 個會話：dwb-host -list -all）\n", "de": "(%d Sitzung(en) in anderen Ordnern: dwb-host -list -all)\n", "ja": "（他のフォルダーに %d 件のセッション: dwb-host -list -all）\n"},
	"[dwb-host] -daemon needs your account key: dwb-host -daemon -key <key from the web console>":           {"zh": "[dwb-host] -daemon 需要你的账号 key：dwb-host -daemon -key <网页控制台里的 key>", "zh-TW": "[dwb-host] -daemon 需要你的帳號 key：dwb-host -daemon -key <網頁控制台裡的 key>", "de": "[dwb-host] -daemon braucht deinen Konto-Key: dwb-host -daemon -key <Key aus der Web-Konsole>", "ja": "[dwb-host] -daemon にはアカウントキーが必要です: dwb-host -daemon -key <Web コンソールのキー>"},
	"[dwb-host] daemon for %s is online: open the web console to browse this machine and start sessions.\n": {"zh": "[dwb-host] %s 的常驻服务已上线：打开网页控制台即可浏览这台电脑并新建会话。\n", "zh-TW": "[dwb-host] %s 的常駐服務已上線：開啟網頁控制台即可瀏覽這台電腦並建立會話。\n", "de": "[dwb-host] Daemon für %s ist online: Öffne die Web-Konsole, um diesen Rechner zu durchsuchen und Sitzungen zu starten.\n", "ja": "[dwb-host] %s のデーモンがオンラインです。Web コンソールからこのマシンを参照してセッションを開始できます。\n"},
}
