package localstorage

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/base"
	"github.com/distribution/distribution/v3/registry/storage/driver/factory"
	"github.com/distribution/distribution/v3/registry/storage/driver/testsuites"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newDriver(t *testing.T) (*storageDriver, string) {
	t.Helper()
	root := t.TempDir()
	d, err := factory.Create(t.Context(), DriverName, map[string]any{"rootdirectory": root})
	require.NoError(t, err)
	b, ok := d.(*base.Base)
	require.True(t, ok)
	sd, ok := b.StorageDriver.(*storageDriver)
	require.True(t, ok)
	sd.sync = &syncer{}
	return sd, root
}

// TestDriverConformance runs the suite that distribution uses for its own drivers.
func TestDriverConformance(t *testing.T) {
	testsuites.Driver(t, func() (driver.StorageDriver, error) {
		return factory.Create(t.Context(), DriverName, map[string]any{"rootdirectory": t.TempDir()})
	}, false)
	require.NoError(t, Flush())
}

func TestOnlyKeptFilesAreFlushed(t *testing.T) {
	d, root := newDriver(t)
	d.sync.workers = syncWorkers // no worker starts, so that the queue can be checked

	upload := "/repo/_uploads/1/data"
	w, err := d.Writer(t.Context(), upload, false)
	require.NoError(t, err)
	_, err = w.Write([]byte("blob"))
	require.NoError(t, err)
	require.NoError(t, w.Commit(t.Context()))
	require.NoError(t, w.Close())
	require.NoError(t, d.PutContent(t.Context(), "/repo/_uploads/1/hashstates/0", []byte("state")))
	assert.Empty(t, d.sync.files)

	require.NoError(t, d.Move(t.Context(), upload, "/blobs/1/data"))
	require.NoError(t, d.PutContent(t.Context(), "/repo/_layers/1/link", []byte("link")))
	assert.Equal(t, map[string]struct{}{
		filepath.Join(root, "blobs/1/data"):        {},
		filepath.Join(root, "repo/_layers/1/link"): {},
	}, d.sync.files)

	d.sync.workers = 0
	d.sync.add(filepath.Join(root, "blobs/1/data"))
	require.NoError(t, d.sync.flush())
	assert.Empty(t, d.sync.files)
	assert.Empty(t, d.sync.dirs)
}

func TestFlushReportsErrorsOnce(t *testing.T) {
	dir := t.TempDir()
	notADir := filepath.Join(dir, "file")
	require.NoError(t, os.WriteFile(notADir, nil, 0o600))

	s := &syncer{}
	s.add(filepath.Join(notADir, "blob")) // ENOTDIR
	require.ErrorContains(t, s.flush(), "flush local storage")
	require.NoError(t, s.flush())

	s.add(filepath.Join(dir, "deleted"))
	require.NoError(t, s.flush())
}

func TestPendingFilesAreReadFromTheArchive(t *testing.T) {
	d, root := newDriver(t)
	const path = "/blobs/1/data"
	onDisk := filepath.Join(root, path)
	modTime := time.Now().Add(-time.Hour)
	// The extraction started, but isn't finished.
	require.NoError(t, os.MkdirAll(filepath.Dir(onDisk), 0o755))
	require.NoError(t, os.WriteFile(onDisk, []byte("con"), 0o600))
	AddPending(onDisk, PendingFile{Content: strings.NewReader("header content trailer"), Offset: 7, Size: 7, ModTime: modTime})

	expectContent := func(want string) {
		t.Helper()
		content, err := d.GetContent(t.Context(), path)
		require.NoError(t, err)
		assert.Equal(t, want, string(content))
		r, err := d.Reader(t.Context(), path, 3)
		require.NoError(t, err)
		defer r.Close()
		content, err = io.ReadAll(r)
		require.NoError(t, err)
		assert.Equal(t, want[3:], string(content))
		info, err := d.Stat(t.Context(), path)
		require.NoError(t, err)
		assert.Equal(t, int64(len(want)), info.Size())
		assert.Equal(t, path, info.Path())
		assert.False(t, info.IsDir())
	}
	expectContent("content")

	require.NoError(t, os.WriteFile(onDisk, []byte("on disk"), 0o600))
	Extracted(onDisk)
	expectContent("on disk")
}
