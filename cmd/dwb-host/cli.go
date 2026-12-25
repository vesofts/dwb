package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// maybeRunSubcommand lets dwb-host act as a single-binary CLI for MCP and Agent Skill setup:
//
//	dwb-host mcp [-key dwbk_...] [-relay https://getdwb.com]
//	dwb-host setup-agent [-key dwbk_...] [-relay https://getdwb.com]
//	dwb-host skill [-relay https://getdwb.com]
func maybeRunSubcommand(args []string) (handled bool, code int) {
	if len(args) == 0 {
		return false, 0
	}
	switch args[0] {
	case "mcp":
		return true, runHostMCP(args[1:])
	case "setup-agent", "setup":
		return true, runHostSetupAgent(args[1:])
	case "skill":
		return true, runHostSkill(args[1:])
	default:
		return false, 0
	}
}

func runHostMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	relayURL := fs.String("relay", defaultRelay, "relay base URL")
	flagKey := fs.String("key", "", "account key (defaults to DWB_KEY or saved ~/.dwb-host key)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	k := loadKey(*flagKey)
	if k == "" {
		fmt.Fprintln(os.Stderr, "dwb-host mcp: missing account key (pass -key dwbk_... or run dwb-host -key ... once)")
		return 2
	}
	endpoint := strings.TrimRight(strings.TrimSpace(*relayURL), "/") + "/mcp"
	client := &http.Client{Timeout: 10 * time.Minute}
	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(line))
		if err != nil {
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+k)
		resp, err := client.Do(req)
		if err != nil {
			writeHostMCPError(os.Stdout, line, -32000, "relay error: "+err.Error())
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		if resp.StatusCode >= 400 {
			writeHostMCPError(os.Stdout, line, -32001, fmt.Sprintf("relay HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
			continue
		}
		os.Stdout.Write(bytes.TrimSpace(body))
		os.Stdout.Write([]byte("\n"))
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintln(os.Stderr, "dwb-host mcp:", err)
		return 1
	}
	return 0
}

func writeHostMCPError(out io.Writer, rawReq []byte, code int, msg string) {
	var env struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(rawReq, &env)
	if len(bytes.TrimSpace(env.ID)) == 0 {
		return
	}
	b, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      env.ID,
		"error":   map[string]any{"code": code, "message": msg},
	})
	out.Write(b)
	out.Write([]byte("\n"))
}

func runHostSkill(args []string) int {
	fs := flag.NewFlagSet("skill", flag.ContinueOnError)
	relayURL := fs.String("relay", defaultRelay, "relay base URL")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	base := strings.TrimRight(strings.TrimSpace(*relayURL), "/")
	resp, err := http.Get(base + "/mcp-skill.md")
	if err != nil || resp.StatusCode != 200 {
		fmt.Fprintf(os.Stderr, "dwb-host skill: failed to fetch %s/mcp-skill.md\n", base)
		return 1
	}
	defer resp.Body.Close()
	_, _ = io.Copy(os.Stdout, io.LimitReader(resp.Body, 256<<10))
	return 0
}

func runHostSetupAgent(args []string) int {
	fs := flag.NewFlagSet("setup-agent", flag.ContinueOnError)
	relayURL := fs.String("relay", defaultRelay, "relay base URL")
	flagKey := fs.String("key", "", "account key (defaults to DWB_KEY or saved ~/.dwb-host key)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	base := strings.TrimRight(strings.TrimSpace(*relayURL), "/")
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dwb-host setup-agent:", err)
		return 1
	}
	resp, err := http.Get(base + "/mcp-skill.md")
	if err != nil || resp.StatusCode != 200 {
		fmt.Fprintf(os.Stderr, "dwb-host setup-agent: failed to fetch %s/mcp-skill.md\n", base)
		return 1
	}
	skillBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	resp.Body.Close()
	for _, rel := range []string{".claude/skills/dwb-bridge", ".codex/skills/dwb-bridge", ".agents/skills/dwb-bridge"} {
		dir := filepath.Join(home, rel)
		if err := os.MkdirAll(dir, 0o755); err == nil {
			_ = os.WriteFile(filepath.Join(dir, "SKILL.md"), skillBytes, 0o644)
		}
	}
	fmt.Println("✓ Installed dwb-bridge Skill into ~/.claude/skills, ~/.codex/skills, ~/.agents/skills")

	k := loadKey(*flagKey)
	if k == "" {
		fmt.Printf("No account key found. Pass -key dwbk_... to auto-configure Remote MCP (%s/mcp).\n", base)
		return 0
	}
	mcpURL := base + "/mcp"
	if claudePath, err := exec.LookPath("claude"); err == nil {
		_ = exec.Command(claudePath, "mcp", "remove", "dwb").Run()
		if exec.Command(claudePath, "mcp", "add", "--transport", "http", "dwb", mcpURL, "--header", "Authorization: Bearer "+k).Run() == nil {
			fmt.Printf("✓ Configured Claude Code Remote MCP (dwb -> %s)\n", mcpURL)
		}
	}
	cursorDir := filepath.Join(home, ".cursor")
	if fi, err := os.Stat(cursorDir); err == nil && fi.IsDir() {
		cfgPath := filepath.Join(cursorDir, "mcp.json")
		doc := map[string]any{}
		if raw, err := os.ReadFile(cfgPath); err == nil {
			_ = json.Unmarshal(raw, &doc)
		}
		servers, _ := doc["mcpServers"].(map[string]any)
		if servers == nil {
			servers = map[string]any{}
		}
		servers["dwb"] = map[string]any{
			"url":     mcpURL,
			"headers": map[string]string{"Authorization": "Bearer " + k},
		}
		doc["mcpServers"] = servers
		if b, err := json.MarshalIndent(doc, "", "  "); err == nil && os.WriteFile(cfgPath, b, 0o600) == nil {
			fmt.Printf("✓ Configured Cursor MCP (%s)\n", cfgPath)
		}
	}
	codexDir := filepath.Join(home, ".codex")
	if fi, err := os.Stat(codexDir); err == nil && fi.IsDir() {
		cfgPath := filepath.Join(codexDir, "config.toml")
		existing, _ := os.ReadFile(cfgPath)
		if !strings.Contains(string(existing), "[mcp_servers.dwb]") {
			block := fmt.Sprintf("\n[mcp_servers.dwb]\nurl = %q\nhttp_headers = { Authorization = %q }\n", mcpURL, "Bearer "+k)
			if f, err := os.OpenFile(cfgPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString(block)
				_ = f.Close()
				fmt.Printf("✓ Configured Codex MCP (%s)\n", cfgPath)
			}
		}
	}
	fmt.Printf("Ready! Remote MCP endpoint: %s\n", mcpURL)
	return 0
}
