package imagebuilder

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCloneLayout(t *testing.T) {
	from, to := t.TempDir(), filepath.Join(t.TempDir(), "clone")
	blob := filepath.Join("blobs", "sha256", "abc")
	require.NoError(t, os.MkdirAll(filepath.Join(from, "blobs", "sha256"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(from, blob), []byte("layer"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(from, "index.json"), []byte("original"), 0o600))

	for range 2 { // the second time replaces what is there
		require.NoError(t, cloneLayout(from, to))
		content, err := os.ReadFile(filepath.Join(to, blob))
		require.NoError(t, err)
		assert.Equal(t, "layer", string(content))

		// Rebuilding the catalog changes the index of the clone.
		require.NoError(t, os.WriteFile(filepath.Join(to, "index.json"), []byte("rebuilt"), 0o600))
		content, err = os.ReadFile(filepath.Join(from, "index.json"))
		require.NoError(t, err)
		assert.Equal(t, "original", string(content))
	}

	require.Error(t, cloneLayout(filepath.Join(from, "missing"), to))
}
