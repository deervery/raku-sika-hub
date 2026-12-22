package qlbackend

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// Each CUPS job has its own process. Remember a printer going silent
// mid-job until that device answers a clean preflight. A printer that
// has always been one-way is unaffected. No payload or serial is stored.
type silenceGuard string

func deviceGuard(dir, uri string) silenceGuard {
	return silenceGuard(filepath.Join(dir, fmt.Sprintf(".silent-%x", sha256.Sum256([]byte(uri)))))
}

func (g silenceGuard) active() bool {
	if g == "" {
		return false
	}
	_, err := os.Stat(string(g))
	return !errors.Is(err, os.ErrNotExist)
}
func (g silenceGuard) set() error {
	if g == "" {
		return nil
	}
	if err := mkdirReadable(filepath.Dir(string(g))); err != nil {
		return err
	}
	err := os.Mkdir(string(g), 0700)
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	return err
}
func (g silenceGuard) clear() error {
	if g == "" {
		return nil
	}
	err := os.Remove(string(g))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
