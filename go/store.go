// Package codexsub uses GPT models through a ChatGPT subscription, via the
// Codex backend: device-code login, a pool of accounts with sticky rotation,
// the model catalog with gpt-<family>-latest aliases, and Responses requests.
//
// It is the Go twin of the Python package in ../python: both read and write
// the same store (docs/store-format.md) and pass the same fixtures (testdata/).
package codexsub

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// AuthError is a login, refresh or credential problem, with a message fit to
// show. Messages never name files, so an app may show them to its users.
type AuthError struct{ Message string }

func (e *AuthError) Error() string { return e.Message }

func authErr(format string, args ...any) error {
	return &AuthError{Message: fmt.Sprintf(format, args...)}
}

// Locked runs fn holding the exclusive lock of the record at path.
func Locked(path string, fn func() error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 != 0 {
		return authErr("The credential directory must have mode 0700.")
	}
	lockPath := strings.TrimSuffix(path, filepath.Ext(path)) + ".lock"
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	return fn()
}

// Read decodes the record at path into v; false when there is none.
func Read(path string, v any) (bool, error) {
	file, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, authErr("The credential record could not be read.")
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, authErr("The credential record could not be read.")
	}
	if info.Mode().Perm()&0o077 != 0 {
		return false, authErr("The credential file must have mode 0600.")
	}
	if err := json.NewDecoder(file).Decode(v); err != nil {
		return false, authErr("The credential record could not be read.")
	}
	return true, nil
}

// Write replaces the record at path atomically. Hold Locked(path) around it.
func Write(path string, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
