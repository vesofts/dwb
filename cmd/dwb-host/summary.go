package main

import (
	"fmt"
	"strings"
)

// Short, human-oriented summaries of operations for the activity log.

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i] + " …"
	}
	return s
}

func readSummary(out string) string {
	switch {
	case strings.Contains(out, "[unchanged since"):
		return "unchanged since last read"
	case strings.HasPrefix(out, "error:"):
		return firstLine(out)
	}
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if len(l) > 7 && l[6] == '\t' {
			n++
		}
	}
	if n == 0 {
		return fmt.Sprintf("listed %d entries", strings.Count(out, "\n"))
	}
	return fmt.Sprintf("read %d lines", n)
}

// preview returns up to n lines of s, each prefixed, plus a "+k lines" note.
func preview(s, prefix string, n int) []string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	var out []string
	for i, l := range lines {
		if i == n {
			out = append(out, fmt.Sprintf("… +%d lines", len(lines)-n))
			break
		}
		out = append(out, prefix+l)
	}
	return out
}

func bashSummary(out string, code int) []string {
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if strings.TrimSpace(out) == "" {
		lines = []string{"(no output)"}
	}
	var res []string
	if len(lines) > 4 {
		res = append(res, fmt.Sprintf("… +%d lines", len(lines)-4))
		lines = lines[len(lines)-4:]
	}
	res = append(res, lines...)
	if code != 0 {
		res = append(res, fmt.Sprintf("%sexit %d%s", cRed, code, cReset))
	}
	return res
}

// editPreview renders OLD/NEW blocks as a red/green diff, at most n lines.
func editPreview(spec string, n int) []string {
	blocks, err := parseEdit(spec)
	if err != nil {
		return nil
	}
	var out []string
	for _, b := range blocks {
		for _, l := range strings.Split(b.old, "\n") {
			out = append(out, cRed+"- "+l+cReset)
		}
		if b.new != "" {
			for _, l := range strings.Split(b.new, "\n") {
				out = append(out, cGreen+"+ "+l+cReset)
			}
		}
	}
	if len(out) > n {
		out = append(out[:n], fmt.Sprintf("… +%d diff lines", len(out)-n))
	}
	return out
}
