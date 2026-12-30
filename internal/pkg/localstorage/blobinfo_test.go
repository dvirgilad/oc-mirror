package localstorage

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func useMemoryDir(t *testing.T, dir string) {
	t.Helper()
	old := memoryDir
	memoryDir = dir
	t.Cleanup(func() { memoryDir = old })
}

func TestBlobInfoCacheIsKeptBetweenRuns(t *testing.T) {
	useMemoryDir(t, t.TempDir())
	persistDir := t.TempDir()

	first := OpenBlobInfoCache(persistDir)
	require.NotEqual(t, persistDir, first.Dir())
	require.NoError(t, os.WriteFile(filepath.Join(first.Dir(), blobInfoFile), []byte("known blobs"), 0o600))
	require.NoError(t, first.Close())
	assert.NoDirExists(t, first.Dir())

	second := OpenBlobInfoCache(persistDir)
	content, err := os.ReadFile(filepath.Join(second.Dir(), blobInfoFile))
	require.NoError(t, err)
	assert.Equal(t, "known blobs", string(content))
	require.NoError(t, second.Close())
}

func TestBlobInfoCacheWithoutCopies(t *testing.T) {
	useMemoryDir(t, t.TempDir())
	persistDir := t.TempDir()

	require.NoError(t, OpenBlobInfoCache(persistDir).Close())
	assert.NoFileExists(t, filepath.Join(persistDir, blobInfoFile))
}

func TestBlobInfoCacheWithoutMemoryDir(t *testing.T) {
	useMemoryDir(t, filepath.Join(t.TempDir(), "missing"))
	persistDir := t.TempDir()

	c := OpenBlobInfoCache(persistDir)
	assert.Equal(t, persistDir, c.Dir())
	require.NoError(t, c.Close())
	assert.DirExists(t, persistDir)
}

func TestBlobInfoCacheRemovesOnlyDirsOfKilledRuns(t *testing.T) {
	useMemoryDir(t, t.TempDir())
	hourAgo := time.Now().Add(-time.Hour)

	running := OpenBlobInfoCache(t.TempDir())
	killed := filepath.Join(memoryDir, memoryDirPrefix+"killed")
	starting := filepath.Join(memoryDir, memoryDirPrefix+"starting")
	other := filepath.Join(memoryDir, "other")
	for _, dir := range []string{killed, starting, other} {
		require.NoError(t, os.Mkdir(dir, 0o700))
	}
	for _, dir := range []string{killed, running.Dir(), other} {
		require.NoError(t, os.Chtimes(dir, hourAgo, hourAgo))
	}

	require.NoError(t, OpenBlobInfoCache(t.TempDir()).Close())
	assert.NoDirExists(t, killed)
	assert.DirExists(t, starting)
	assert.DirExists(t, other)
	assert.DirExists(t, running.Dir())
	require.NoError(t, running.Close())
}
