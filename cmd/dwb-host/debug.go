package main

// -debug writes a trace of what dwb-host does (relay calls, polls, requests
// from the agent, errors) to ~/.dwb-host/logs/debug-<session>.log. -check
// tests the connection once and exits.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var (
	debugMu   sync.Mutex
	debugFile *os.File
)

func startDebug() string {
	dir := filepath.Join(filepath.Dir(sessionDir()), "logs")
	_ = os.MkdirAll(dir, 0o700)
	p := filepath.Join(dir, "debug-"+filepath.Base(sessionName)+".log")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return ""
	}
	debugFile = f
	dbg("---- dwb-host %s started (%s) ----", version, time.Now().Format(time.RFC3339))
	return p
}

func dbg(format string, args ...any) {
	if debugFile == nil {
		return
	}
	debugMu.Lock()
	defer debugMu.Unlock()
	fmt.Fprintf(debugFile, "%s %s\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(format, args...))
}

// runCheck tests the connection to the relay and the account key.
func runCheck(relay, key string) int {
	ok := true
	line := func(good bool, format string, args ...any) {
		mark := cGreen + "✓" + cReset
		if !good {
			mark, ok = cRed+"✗"+cReset, false
		}
		fmt.Printf("%s %s\n", mark, fmt.Sprintf(format, args...))
	}
	c := &http.Client{Timeout: 10 * time.Second}
	fmt.Printf("dwb-host %s · %s\nrelay: %s\n", version, platformName(), relay)
	t0 := time.Now()
	resp, err := c.Get(relay + "/healthz")
	if err != nil {
		line(false, L("cannot reach the relay: %v"), err)
		return 1
	}
	resp.Body.Close()
	line(resp.StatusCode == 200, L("relay reachable (HTTP %d, %d ms)"), resp.StatusCode, time.Since(t0).Milliseconds())
	if r, err := c.Get(relay + "/v1/host/release"); err == nil {
		var v struct{ Version string }
		_ = json.NewDecoder(r.Body).Decode(&v)
		r.Body.Close()
		if v.Version != "" {
			line(!needsUpdate(version, v.Version), L("latest dwb-host version: %s (yours: %s)"), v.Version, version)
		}
	}
	if key == "" {
		line(false, L("no account key: sessions will not appear in a web account (use -key <key from the web console>)"))
	} else {
		req, _ := http.NewRequest("GET", relay+"/v1/host/whoami", nil)
		req.Header.Set("X-DWB-Key", key)
		r, err := c.Do(req)
		if err != nil {
			line(false, L("could not check the key: %v"), err)
		} else {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 4096))
			r.Body.Close()
			var w struct{ Account string }
			if r.StatusCode == 200 && json.Unmarshal(body, &w) == nil && w.Account != "" {
				line(true, L("account key accepted: %s"), w.Account)
			} else {
				line(false, L("account key rejected: %s"), strings.TrimSpace(string(body)))
			}
		}
	}
	if ok {
		return 0
	}
	return 1
}
