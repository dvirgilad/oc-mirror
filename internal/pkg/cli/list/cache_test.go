package list

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/oc-mirror/v2/internal/pkg/mirror"
)

func TestCachedCatalogConfigs(t *testing.T) {
	entry := filepath.Join(t.TempDir(), "redhat-operator-index", "abc123")
	configs := filepath.Join(entry, "configs")
	require.NoError(t, os.MkdirAll(configs, 0o755))

	// no marker: an interrupted extraction must not be used
	_, ok := cachedCatalogConfigs(entry)
	assert.False(t, ok)

	require.NoError(t, os.WriteFile(filepath.Join(entry, catalogCacheMarker), []byte("configs"), 0o644))
	got, ok := cachedCatalogConfigs(entry)
	require.True(t, ok)
	assert.Equal(t, configs, got)

	// marker pointing at a missing directory is not a hit
	require.NoError(t, os.RemoveAll(configs))
	_, ok = cachedCatalogConfigs(entry)
	assert.False(t, ok)
}

func TestCacheBaseDir(t *testing.T) {
	t.Setenv("OC_MIRROR_CACHE", "/from/env")
	got, err := cacheBaseDir(mirror.CopyOptions{Global: &mirror.GlobalOptions{CacheDir: "/from/flag"}})
	require.NoError(t, err)
	assert.Equal(t, "/from/flag", got)

	got, err = cacheBaseDir(mirror.CopyOptions{Global: &mirror.GlobalOptions{}})
	require.NoError(t, err)
	assert.Equal(t, "/from/env", got)

	t.Setenv("OC_MIRROR_CACHE", "")
	t.Setenv("HOME", "/home/someone")
	got, err = cacheBaseDir(mirror.CopyOptions{})
	require.NoError(t, err)
	assert.Equal(t, "/home/someone", got)
}
