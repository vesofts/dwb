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

var defaultRelayURL = "https://getdwb.com"

// runMCP runs a stdio JSON-RPC 2.0 MCP server that forwards every request to
// POST <relay>/mcp using either an account key (dwbk_...) or .dwb/session.json.
func runMCP(args []string) int {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	relay := fs.String("relay", os.Getenv("DWB_RELAY"), "relay base URL (default: https://getdwb.com)")
	key := fs.String("key", os.Getenv("DWB_KEY"), "account key (dwbk_...) or session client token")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	base := strings.TrimRight(strings.TrimSpace(*relay), "/")
	tok := strings.TrimSpace(*key)
	if tok == "" {
		if s, err := loadSession(); err == nil {
			tok = s.ClientToken
			if base == "" {
				base = strings.TrimRight(s.Relay, "/")
			}
		}
	}
	if base == "" {
		base = defaultRelayURL
	}
	if tok == "" {
		fmt.Fprintln(os.Stderr, "dwb mcp: pass --key dwbk_... (or set DWB_KEY, or run inside a joined .dwb directory)")
		return 2
	}
	return serveStdioMCP(base+"/mcp", tok, os.Stdin, os.Stdout, os.Stderr)
}

func serveStdioMCP(endpoint, token string, in io.Reader, out, errOut io.Writer) int {
	client := &http.Client{Timeout: 10 * time.Minute}
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		req, err := http.NewRequest(http.MethodPost, endpoint, bytes.NewReader(line))
		if err != nil {
			fmt.Fprintf(errOut, "dwb mcp: request error: %v\n", err)
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			writeMCPError(out, line, -32000, "relay connection failed: "+err.Error())
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		resp.Body.Close()
		if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent || len(bytes.TrimSpace(body)) == 0 {
			continue
		}
		if resp.StatusCode >= 400 {
			writeMCPError(out, line, -32001, fmt.Sprintf("relay HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body))))
			continue
		}
		out.Write(bytes.TrimSpace(body))
		out.Write([]byte("\n"))
	}
	if err := scanner.Err(); err != nil {
		fmt.Fprintf(errOut, "dwb mcp: stdin error: %v\n", err)
		return 1
	}
	return 0
}

func writeMCPError(out io.Writer, rawReq []byte, code int, msg string) {
	var envelope struct {
		ID json.RawMessage `json:"id"`
	}
	_ = json.Unmarshal(rawReq, &envelope)
	if len(bytes.TrimSpace(envelope.ID)) == 0 {
		return
	}
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      envelope.ID,
		"error":   map[string]any{"code": code, "message": msg},
	}
	b, _ := json.Marshal(resp)
	out.Write(b)
	out.Write([]byte("\n"))
}

// runSetup installs the universal dwb-bridge Agent Skill and configures Remote MCP
// in detected local agents (Claude Code, Codex CLI, Cursor).
func runSetup(args []string) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	relay := fs.String("relay", os.Getenv("DWB_RELAY"), "relay base URL")
	key := fs.String("key", os.Getenv("DWB_KEY"), "account key (dwbk_...)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	base := strings.TrimRight(strings.TrimSpace(*relay), "/")
	if base == "" {
		base = defaultRelayURL
	}
	home, err := os.UserHomeDir()
	if err != nil {
		fmt.Fprintln(os.Stderr, "dwb setup: cannot locate home directory:", err)
		return 1
	}
	// 1. Download and write universal Agent Skill
	resp, err := http.Get(base + "/mcp-skill.md")
	if err != nil || resp.StatusCode != 200 {
		fmt.Fprintf(os.Stderr, "dwb setup: failed to fetch %s/mcp-skill.md\n", base)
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

	tok := strings.TrimSpace(*key)
	if tok == "" {
		fmt.Printf("Next: run `dwb setup --key dwbk_YOUR_KEY` to auto-configure Remote MCP (%s/mcp)\n", base)
		return 0
	}
	mcpURL := base + "/mcp"
	if claudePath, err := exec.LookPath("claude"); err == nil {
		_ = exec.Command(claudePath, "mcp", "remove", "dwb").Run()
		cmd := exec.Command(claudePath, "mcp", "add", "--transport", "http", "dwb", mcpURL, "--header", "Authorization: Bearer "+tok)
		if cmd.Run() == nil {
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
			"headers": map[string]string{"Authorization": "Bearer " + tok},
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
			block := fmt.Sprintf("\n[mcp_servers.dwb]\nurl = %q\nhttp_headers = { Authorization = %q }\n", mcpURL, "Bearer "+tok)
			if f, err := os.OpenFile(cfgPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
				_, _ = f.WriteString(block)
				_ = f.Close()
				fmt.Printf("✓ Configured Codex MCP (%s)\n", cfgPath)
			}
		}
	}
	fmt.Printf("Ready! Remote MCP URL: %s\n", mcpURL)
	return 0
}
