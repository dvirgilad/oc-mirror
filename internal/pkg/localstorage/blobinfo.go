package localstorage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// blobInfoFile is the file name that containers/image uses in types.SystemContext.BlobInfoCacheDir.
const blobInfoFile = "blob-info-cache-v1.sqlite"

// memoryDir is a directory in memory. It only exists on Linux.
var memoryDir = "/dev/shm"

const memoryDirPrefix = "oc-mirror-"

// BlobInfoCache is where containers/image records which repositories have a blob, so that it
// can mount layers shared by several images instead of copying them again.
//
// containers/image flushes that database to the disk, holding an exclusive lock, for every
// blob it copies. This makes parallel copies wait for each other, so the database is kept in
// memory during the run if possible. Losing it only means copying some shared layers again.
type BlobInfoCache struct {
	dir     string
	persist string   // "" if dir is persistent already
	lock    *os.File // dir, locked while in use
}

// OpenBlobInfoCache opens the cache that is stored in persistDir between runs.
func OpenBlobInfoCache(persistDir string) *BlobInfoCache {
	removeStaleDirs()
	dir, err := os.MkdirTemp(memoryDir, memoryDirPrefix)
	if err != nil {
		return &BlobInfoCache{dir: persistDir}
	}
	c := &BlobInfoCache{dir: dir, persist: filepath.Join(persistDir, blobInfoFile)}
	c.lock, err = lockDir(dir)
	if err == nil {
		err = copyFile(c.persist, filepath.Join(dir, blobInfoFile))
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		c.removeDir()
		return &BlobInfoCache{dir: persistDir}
	}
	return c
}

// removeStaleDirs frees the memory of runs that were killed. Their locks are gone.
func removeStaleDirs() {
	dirs, _ := filepath.Glob(filepath.Join(memoryDir, memoryDirPrefix+"*"))
	for _, dir := range dirs {
		// A run that just started may not have the lock yet.
		if info, err := os.Lstat(dir); err != nil || !info.IsDir() || time.Since(info.ModTime()) < time.Minute {
			continue
		}
		if lock, err := lockDir(dir); err == nil {
			os.RemoveAll(dir)
			lock.Close()
		}
	}
}

func lockDir(dir string) (*os.File, error) {
	f, err := os.Open(dir)
	if err != nil {
		return nil, err //nolint:wrapcheck // names the directory already
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", dir, err)
	}
	return f, nil
}

func (c *BlobInfoCache) removeDir() {
	os.RemoveAll(c.dir)
	if c.lock != nil {
		c.lock.Close()
	}
}

// Dir is the value for types.SystemContext.BlobInfoCacheDir.
func (c *BlobInfoCache) Dir() string {
	if c == nil {
		return ""
	}
	return c.dir
}

// Close stores the cache for the next run. No copy may be running.
func (c *BlobInfoCache) Close() error {
	if c == nil || c.persist == "" {
		return nil
	}
	defer c.removeDir()
	tmp := c.persist + ".tmp"
	err := copyFile(filepath.Join(c.dir, blobInfoFile), tmp)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // nothing was copied
	}
	if err == nil {
		err = os.Rename(tmp, c.persist)
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("store blob info cache: %w", err)
	}
	return nil
}

func copyFile(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err //nolint:wrapcheck // names the file already
	}
	return os.WriteFile(to, data, 0o600) //nolint:wrapcheck,gosec // names the file already, which is in the user's cache directory
}
