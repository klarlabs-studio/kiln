//go:build !unix

package statefile

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Where openat and O_NOFOLLOW are missing, each name is checked with
// Lstat and then used: two steps, not one.
func walk(base string, dirs []string, create bool) (string, error) {
	at := base
	for _, d := range dirs {
		if err := plainName(d); err != nil {
			return "", err
		}
		at = filepath.Join(at, d)
		info, err := os.Lstat(at)
		if os.IsNotExist(err) && create {
			if err = os.Mkdir(at, 0o750); err == nil || os.IsExist(err) {
				info, err = os.Lstat(at)
			}
		}
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fmt.Errorf("%s: %w", d, ErrNotStateFile)
		}
	}
	return at, nil
}

func read(base string, dirs []string, name string, limit int64) ([]byte, error) {
	if err := plainName(name); err != nil {
		return nil, err
	}
	// The leaf only: a name is never a path (CWE-73).
	leaf := filepath.Base(name)
	if leaf != name {
		return nil, ErrNotStateFile
	}
	dir, err := walk(base, dirs, false)
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, leaf)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("%s: %w", name, ErrNotStateFile)
	}
	f, err := os.Open(path) //nolint:gosec // checked above as a regular file
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s: %w", name, ErrNotStateFile)
	}
	return data, nil
}

func write(base string, dirs []string, name string, data []byte, perm fs.FileMode) error {
	if err := plainName(name); err != nil {
		return err
	}
	// The leaf only: a name is never a path (CWE-73).
	leaf := filepath.Base(name)
	if leaf != name {
		return ErrNotStateFile
	}
	dir, err := walk(base, dirs, true)
	if err != nil {
		return err
	}
	var salt [8]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+leaf+"-"+hex.EncodeToString(salt[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm.Perm()) //nolint:gosec // a fresh name in the checked folder
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp) }()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmp, perm.Perm()); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, leaf))
}

func remove(base string, dirs []string, name string) error {
	if err := plainName(name); err != nil {
		return err
	}
	// The leaf only: a name is never a path (CWE-73).
	leaf := filepath.Base(name)
	if leaf != name {
		return ErrNotStateFile
	}
	dir, err := walk(base, dirs, false)
	if err != nil {
		return err
	}
	return os.Remove(filepath.Join(dir, leaf))
}
