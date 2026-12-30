package localstorage

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
)

// syncWorkers is high because file systems flush concurrent requests together.
const syncWorkers = 32

var defaultSyncer = &syncer{}

// Flush waits until everything written to the local storage is on the disk. It returns the
// errors since the last call, in which case the storage may be incomplete.
func Flush() error {
	return defaultSyncer.flush()
}

// syncer flushes files, and the directories that name them, to the disk in the background.
type syncer struct {
	mu      sync.Mutex
	files   map[string]struct{}
	dirs    map[string]struct{}
	workers int
	idle    sync.WaitGroup
	errs    []error
}

func (s *syncer) add(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files == nil {
		s.files, s.dirs = map[string]struct{}{}, map[string]struct{}{}
	}
	s.files[path] = struct{}{}
	s.dirs[filepath.Dir(path)] = struct{}{}
	s.startWorker(s.syncFiles)
}

func (s *syncer) startWorker(run func()) {
	if s.workers >= syncWorkers {
		return
	}
	s.workers++
	s.idle.Add(1)
	go func() {
		defer s.idle.Done()
		run()
	}()
}

func (s *syncer) syncFiles() { s.syncAll(func() map[string]struct{} { return s.files }) }

func (s *syncer) syncDirs() { s.syncAll(func() map[string]struct{} { return s.dirs }) }

func (s *syncer) syncAll(pending func() map[string]struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for {
		path, ok := takeAny(pending())
		if !ok {
			s.workers--
			return
		}
		s.mu.Unlock()
		err := syncPath(path)
		s.mu.Lock()
		if err != nil {
			s.errs = append(s.errs, err)
		}
	}
}

func takeAny(paths map[string]struct{}) (string, bool) {
	for path := range paths {
		delete(paths, path)
		return path, true
	}
	return "", false
}

func (s *syncer) flush() error {
	s.idle.Wait()
	s.mu.Lock()
	for range min(len(s.dirs), syncWorkers) {
		s.startWorker(s.syncDirs)
	}
	s.mu.Unlock()
	s.idle.Wait()

	s.mu.Lock()
	defer s.mu.Unlock()
	err := errors.Join(s.errs...)
	s.errs = nil
	return err
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // deleted or replaced meanwhile
	}
	if err != nil {
		return fmt.Errorf("flush local storage: %w", err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		return fmt.Errorf("flush local storage: %w", err)
	}
	return nil
}
