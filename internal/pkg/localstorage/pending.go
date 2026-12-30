package localstorage

import (
	"io"
	"sync"
	"time"

	"github.com/distribution/distribution/v3/registry/storage/driver"
)

// PendingFile is the content of a file that is still being extracted from an archive.
type PendingFile struct {
	Content io.ReaderAt
	Offset  int64
	Size    int64
	ModTime time.Time
}

func (f PendingFile) reader(offset int64) io.Reader {
	offset = min(offset, f.Size)
	return io.NewSectionReader(f.Content, f.Offset+offset, f.Size-offset)
}

func (f PendingFile) info(path string) driver.FileInfo { //nolint:ireturn // required by driver.StorageDriver
	return driver.FileInfoInternal{FileInfoFields: driver.FileInfoFields{Path: path, Size: f.Size, ModTime: f.ModTime}}
}

// pending has the files, by path on the disk, that the storage driver reads from an archive
// because they are not on the disk yet.
var pending = pendingFiles{files: map[string]PendingFile{}}

type pendingFiles struct {
	mu    sync.RWMutex
	files map[string]PendingFile
}

func (p *pendingFiles) get(path string) (PendingFile, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	f, ok := p.files[path]
	return f, ok
}

// AddPending makes the storage serve the file at path, below its root directory, from file
// until Extracted is called for it.
func AddPending(path string, file PendingFile) {
	pending.mu.Lock()
	defer pending.mu.Unlock()
	pending.files[path] = file
}

// Extracted tells that the file at path is complete on the disk.
func Extracted(path string) {
	pending.mu.Lock()
	defer pending.mu.Unlock()
	delete(pending.files, path)
}
