// Package fileutil contains shared filesystem operations for local artifacts.
package fileutil

import (
	"errors"
	"io"
	"os"
	"path/filepath"
)

// Replace publishes a complete file in one rename. A failed render never
// truncates an earlier export. The temporary file stays on the same volume.
func Replace(path string, write func(io.Writer) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".novel-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := errors.Join(write(f), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
