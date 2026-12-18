//go:build windows

package main

import "os"

// Windows does not support FlushFileBuffers on ordinary directory handles.
// Callers still sync the inbox temp file and each attachment before closing.
func syncInboxDir(string) error { return nil }

// FileInfo.Sys on Windows does not expose the link count.
func mayHaveAliases(os.FileInfo) bool { return true }
