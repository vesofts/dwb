//go:build !windows

package main

import (
	"os"
	"syscall"
)

// A single-link file outside the state tree cannot be a hardlink alias.
func mayHaveAliases(st os.FileInfo) bool {
	stat, ok := st.Sys().(*syscall.Stat_t)
	return !ok || stat.Nlink > 1
}

func syncInboxDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}
