package updatecheck

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	cacheDir  = "kiln/release-check"
	cacheFile = "latest.json"
	interval  = 24 * time.Hour
)

type entry struct {
	Attempted time.Time `json:"attempted"`
	Latest    string    `json:"latest"`
}

// openCache confines file operations to the cache directory.
func openCache(base string) (*os.Root, error) {
	if !filepath.IsAbs(base) {
		return nil, errors.New("release check: cache path is not absolute")
	}
	if err := os.MkdirAll(base, 0o700); err != nil {
		return nil, err
	}
	parent, err := os.OpenRoot(base)
	if err != nil {
		return nil, err
	}
	defer func() { _ = parent.Close() }()
	if err := parent.MkdirAll(cacheDir, 0o700); err != nil {
		return nil, err
	}
	return parent.OpenRoot(cacheDir)
}

// lockCache holds the directory itself across the read, request and write.
// A competing process skips the check, and process exit releases the lock.
func lockCache(root *os.Root) (*os.File, error) {
	dir, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	info, err := dir.Stat()
	if err == nil && private(info) {
		if err = unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB); err == nil {
			return dir, nil
		}
	}
	_ = dir.Close()
	return nil, errors.New("release check: cache directory unavailable")
}

func loadCache(root *os.Root, now time.Time) (entry, bool) {
	f, err := root.OpenFile(cacheFile, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return entry{}, false
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || !private(info) || info.ModTime().After(now) ||
		info.Sys().(*syscall.Stat_t).Nlink != 1 {
		return entry{}, false
	}
	var last entry
	data, err := readLimited(f, localLimit)
	if err != nil || json.Unmarshal(data, &last) != nil || last.Attempted.IsZero() ||
		last.Attempted.After(now) || now.Sub(last.Attempted) >= interval {
		return entry{}, false
	}
	if last.Latest != "" {
		if _, ok := stableVersion(last.Latest); !ok {
			return entry{}, false
		}
	}
	return last, true
}

func private(info os.FileInfo) bool {
	return info.Mode().Perm()&0o077 == 0 && int(info.Sys().(*syscall.Stat_t).Uid) == os.Geteuid()
}

func saveCache(root *os.Root, last entry) error {
	name := ".latest-" + rand.Text()
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = root.Remove(name) }()
	defer func() { _ = f.Close() }()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if err := json.NewEncoder(f).Encode(last); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return root.Rename(name, cacheFile)
}
