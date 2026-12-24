package main

// Browser use and computer use. The agent's `dwb browser ...` and
// `dwb computer ...` calls are carried out by the operator inside the DWB
// desktop app (operator/ in this repository): it owns the agent's browser and
// the macOS/Windows permissions for driving other apps, so the host only finds
// it and forwards the call. The host works the same whether the app started it,
// adopted it, or the user ran it from a terminal; the app has to be running
// with its Agent-control switch on.
//
// The operator advertises itself in <app dir>/operator.json (endpoint, pid) and
// <app dir>/operator.token (bearer token). Both are read on every call, so an
// app restart needs no reconnect.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/vesofts/dwb/internal/proto"
)

// Exit code 3 means "not available here": no app, a switch that is off, a
// missing system permission. The agent should tell the user, not retry.
const operatorUnavailable = 3

const operatorNoApp = "[NO OPERATOR] The DWB desktop app is not running on this computer, so browser and computer use are not available. " +
	"Ask the user to open DWB and switch on Settings → Agent control, then try again."

type operatorEndpoint struct {
	Kind string `json:"kind"` // "unix" or "pipe"
	Path string `json:"path"`
}

type operatorInfo struct {
	Endpoint operatorEndpoint `json:"endpoint"`
	PID      int              `json:"pid"`
	Version  string           `json:"version"`
}

type operatorCall struct {
	Op      string   `json:"op"`
	Args    []string `json:"args"`
	Stdin   string   `json:"stdin,omitempty"`
	Session string   `json:"session"`
	Cwd     string   `json:"cwd,omitempty"`
	Timeout int      `json:"timeout,omitempty"`
}

type operatorReply struct {
	Output   string `json:"output"`
	ExitCode int    `json:"exit_code"`
	Files    []struct {
		Name string `json:"name"`
		Data string `json:"data"`
	} `json:"files"`
	Error string `json:"error"`
}

// operatorDir is where the app keeps operator.json; DWB_OPERATOR_DIR points
// the host elsewhere (tests, a second app profile).
func operatorDir() string {
	if d := os.Getenv("DWB_OPERATOR_DIR"); d != "" {
		return d
	}
	return appDir()
}

func readOperator() (operatorInfo, string, error) {
	dir := operatorDir()
	var info operatorInfo
	raw, err := os.ReadFile(filepath.Join(dir, "operator.json"))
	if err != nil {
		return info, "", err
	}
	if err := json.Unmarshal(raw, &info); err != nil || info.Endpoint.Path == "" {
		return info, "", errors.New("operator.json is unreadable")
	}
	tok, err := os.ReadFile(filepath.Join(dir, "operator.token"))
	if err != nil {
		return info, "", err
	}
	return info, strings.TrimSpace(string(tok)), nil
}

// operator runs one browser/computer call in the app and returns what the
// agent sees: text, screenshots, exit code.
func (h *host) operator(pr *proto.Request) (string, []proto.File, int) {
	timeout := pr.Timeout
	if timeout <= 0 {
		timeout = 120
	}
	call := operatorCall{Op: pr.Op, Args: pr.Args, Stdin: pr.Stdin, Session: h.code, Cwd: h.dir, Timeout: timeout}
	body, _ := json.Marshal(call)
	// A restarting app leaves the old endpoint behind for a moment: one retry
	// that re-reads operator.json covers it.
	rejected := false
	for attempt := 0; attempt < 2; attempt++ {
		info, token, err := readOperator()
		if err != nil {
			return operatorNoApp, nil, operatorUnavailable
		}
		reply, status, err := postOperator(info, token, body, time.Duration(timeout+20)*time.Second)
		if err == nil && status == http.StatusUnauthorized {
			rejected = true
			time.Sleep(300 * time.Millisecond)
			continue
		}
		if err != nil {
			if isGone(err) {
				rejected = false
				time.Sleep(300 * time.Millisecond)
				continue
			}
			return "error: the DWB app did not answer: " + err.Error(), nil, 1
		}
		if status != http.StatusOK {
			msg := reply.Error
			if msg == "" {
				msg = fmt.Sprintf("HTTP %d", status)
			}
			return "error: the DWB app refused the call: " + msg, nil, 1
		}
		var files []proto.File
		for _, f := range reply.Files {
			data, err := base64.StdEncoding.DecodeString(f.Data)
			if err != nil {
				return "error: the DWB app sent a damaged file " + f.Name, nil, 1
			}
			files = append(files, proto.File{Name: f.Name, Data: data})
		}
		return reply.Output, files, reply.ExitCode
	}
	if rejected {
		return "[NO OPERATOR] The DWB app did not accept this computer's login (it may be restarting). Try again in a few seconds; if it keeps failing, ask the user to restart DWB.", nil, operatorUnavailable
	}
	return operatorNoApp, nil, operatorUnavailable
}

// isGone reports "nobody is listening": the app quit and left its files.
func isGone(err error) bool {
	if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist) {
		return true
	}
	var op *net.OpError
	return errors.As(err, &op) && (op.Op == "dial")
}

func postOperator(info operatorInfo, token string, body []byte, timeout time.Duration) (operatorReply, int, error) {
	var out operatorReply
	client := &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialOperator(ctx, info.Endpoint)
			},
			DisableKeepAlives: true,
		},
	}
	req, err := http.NewRequest(http.MethodPost, "http://operator/call", bytes.NewReader(body))
	if err != nil {
		return out, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return out, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return out, resp.StatusCode, err
	}
	_ = json.Unmarshal(raw, &out)
	return out, resp.StatusCode, nil
}

// operatorActivity is the line the local activity log shows for a call.
func operatorActivity(pr *proto.Request, output string, files []proto.File, code int) (string, string, []string) {
	title := "Browser"
	if pr.Op == proto.OpComputer {
		title = "Computer"
	}
	arg := strings.Join(pr.Args, " ")
	if r := []rune(arg); len(r) > 100 {
		arg = string(r[:100]) + "…"
	}
	detail := preview(output, "", 3)
	if len(files) > 0 {
		detail = append(detail, fmt.Sprintf("%d image(s)", len(files)))
	}
	return title, arg, detail
}
