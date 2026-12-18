package main

// Read-only browsing of the session's workspace (h.dir) for the web
// console's changes panel: OpTree lists a directory, OpPeek reads a text
// file. Neither is agent activity: nothing is recorded, posted or shown.

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// maxPeekBytes is the largest file OpPeek returns the text of.
const maxPeekBytes = 2 << 20

// peekSniff is how many leading bytes decide whether a file is binary.
const peekSniff = 8000

var errOutside = errors.New("outside the workspace")

// workspaceResolve maps a workspace-relative path to an absolute one whose
// real (symlink-resolved) location is inside the workspace. It returns the
// cleaned rel ("" for the root), the joined path and the real path.
func (h *host) workspaceResolve(rel string) (string, string, string, error) {
	if strings.ContainsRune(rel, 0) {
		return "", "", "", errors.New("invalid path")
	}
	if filepath.IsAbs(rel) || strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, `\`) || filepath.VolumeName(rel) != "" {
		return "", "", "", errOutside
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." {
		clean = ""
	}
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", "", "", errOutside
	}
	rootReal, err := filepath.EvalSymlinks(h.dir)
	if err != nil {
		return "", "", "", err
	}
	full := filepath.Join(h.dir, clean)
	real, err := filepath.EvalSymlinks(full)
	if err != nil {
		return "", "", "", err
	}
	if !withinRoot(rootReal, real) || privatePath(real) {
		return "", "", "", errOutside
	}
	return filepath.ToSlash(clean), full, real, nil
}

func withinRoot(rootReal, real string) bool {
	return real == rootReal || strings.HasPrefix(real, strings.TrimSuffix(rootReal, string(filepath.Separator))+string(filepath.Separator))
}

type treeEntry struct {
	Name string    `json:"name"`
	Path string    `json:"path"`
	Dir  bool      `json:"dir"`
	Size int64     `json:"size"`
	Mod  time.Time `json:"mod"`
}

// workspaceTree: Args [rel, "-a"?] -> JSON {path, entries, more?}.
func (h *host) workspaceTree(args []string) (string, int) {
	rel, hidden := "", false
	for i, a := range args {
		if i > 0 && a == "-a" {
			hidden = true
		} else if i == 0 {
			rel = a
		}
	}
	clean, full, _, err := h.workspaceResolve(rel)
	if err != nil {
		return err.Error(), 1
	}
	st, err := os.Stat(full)
	if err != nil {
		return err.Error(), 1
	}
	if !st.IsDir() {
		return clean + ": not a directory", 1
	}
	des, err := os.ReadDir(full)
	if err != nil {
		return err.Error(), 1
	}
	rootReal, err := filepath.EvalSymlinks(h.dir)
	if err != nil {
		return err.Error(), 1
	}
	out := struct {
		Path    string      `json:"path"`
		Entries []treeEntry `json:"entries"`
		More    int         `json:"more,omitempty"`
	}{Path: clean, Entries: []treeEntry{}}
	for _, de := range des {
		name := de.Name()
		if name == ".git" || (!hidden && strings.HasPrefix(name, ".")) {
			continue
		}
		p := filepath.Join(full, name)
		e := treeEntry{Name: name, Path: strings.TrimPrefix(clean+"/"+name, "/"), Dir: de.IsDir()}
		fi, err := de.Info()
		if err != nil {
			continue
		}
		e.Size, e.Mod = fi.Size(), fi.ModTime()
		if fi.Mode()&os.ModeSymlink != 0 {
			real, err := filepath.EvalSymlinks(p)
			if err != nil || !withinRoot(rootReal, real) || privatePath(real) {
				continue // dangling or escaping: not listed
			}
			if t, err := os.Stat(real); err == nil {
				e.Dir, e.Size, e.Mod = t.IsDir(), t.Size(), t.ModTime()
			}
		}
		out.Entries = append(out.Entries, e)
	}
	sort.Slice(out.Entries, func(i, j int) bool {
		a, b := out.Entries[i], out.Entries[j]
		if a.Dir != b.Dir {
			return a.Dir
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
	if len(out.Entries) > maxEntries {
		out.More = len(out.Entries) - maxEntries
		out.Entries = out.Entries[:maxEntries]
	}
	data, _ := json.Marshal(out)
	return string(data), 0
}

// workspacePeek: Args [rel] -> JSON {path, size, binary, too_large, text?}.
func (h *host) workspacePeek(args []string) (string, int) {
	rel := ""
	if len(args) > 0 {
		rel = args[0]
	}
	clean, _, real, err := h.workspaceResolve(rel)
	if err != nil {
		return err.Error(), 1
	}
	st, err := os.Stat(real)
	if err != nil {
		return err.Error(), 1
	}
	if !st.Mode().IsRegular() {
		return clean + ": not a regular file", 1
	}
	out := struct {
		Path     string  `json:"path"`
		Size     int64   `json:"size"`
		Binary   bool    `json:"binary"`
		TooLarge bool    `json:"too_large"`
		Text     *string `json:"text,omitempty"`
	}{Path: clean, Size: st.Size()}
	if st.Size() > maxPeekBytes {
		out.TooLarge = true
	} else {
		f, err := os.Open(real)
		if err != nil {
			return err.Error(), 1
		}
		data, err := io.ReadAll(io.LimitReader(f, maxPeekBytes+1))
		f.Close()
		if err != nil {
			return err.Error(), 1
		}
		if len(data) > maxPeekBytes { // grew since stat
			out.TooLarge, out.Size = true, int64(len(data))
		} else if looksBinary(data) {
			out.Binary = true
		} else {
			s := string(data)
			out.Text = &s
		}
	}
	data, _ := json.Marshal(out)
	return string(data), 0
}

// looksBinary checks the first peekSniff bytes for NUL or invalid UTF-8,
// ignoring a multi-byte character cut off at the end of the sample.
func looksBinary(data []byte) bool {
	sample := data
	if len(sample) > peekSniff {
		sample = sample[:peekSniff]
	}
	for _, b := range sample {
		if b == 0 {
			return true
		}
	}
	if len(data) > peekSniff {
		// drop a trailing incomplete rune (at most utf8.UTFMax-1 bytes)
		for i := 1; i < utf8.UTFMax && i <= len(sample); i++ {
			start := len(sample) - i
			if utf8.RuneStart(sample[start]) {
				if !utf8.FullRune(sample[start:]) {
					sample = sample[:start]
				}
				break
			}
		}
	}
	return !utf8.Valid(sample)
}
