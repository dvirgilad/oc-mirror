package utils

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteFile(t *testing.T) {
	content := bytes.Repeat([]byte("0123456789"), copyBufferSize/4) // more than two buffers
	path := filepath.Join(t.TempDir(), "new", "dir", "file")
	for _, size := range []int{len(content), copyBufferSize, 3, 0} { // each replaces the last one
		require.NoError(t, WriteFile(path, iotest.HalfReader(bytes.NewReader(content)), 0o640, int64(size)))
		got, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.True(t, bytes.Equal(content[:size], got), "size %d", size)
	}

	err := WriteFile(path, iotest.ErrReader(assert.AnError), 0o640, 10)
	require.ErrorIs(t, err, assert.AnError)
}

func TestSanitizeArchivePath(t *testing.T) {
	cases := []struct {
		name        string
		basedir     string
		filepath    string
		expected    string
		expectedErr bool
	}{
		{
			name:     "absolute path",
			basedir:  "/workdir",
			filepath: "path/to/file",
			expected: "/workdir/path/to/file",
		},
		{
			name:     "relative to current path",
			basedir:  "./workdir",
			filepath: "path/to/file",
			expected: "workdir/path/to/file",
		},
		{
			name:     "current dir as '.'",
			basedir:  ".",
			filepath: "path/to/file",
			expected: "path/to/file",
		},
		{
			name:     "filepath starts with '.'",
			basedir:  ".",
			filepath: "./path/to/file",
			expected: "path/to/file",
		},
		{
			name:     "hidden file in '.'",
			basedir:  ".",
			filepath: ".hidden",
			expected: ".hidden",
		},
		{
			name:     "non-tainted '..'",
			basedir:  "/workdir",
			filepath: "../workdir/path/to/file",
			expected: "/workdir/path/to/file",
		},
		{
			name:        "tainted '..'",
			basedir:     ".",
			filepath:    "../../../../../../../../../../../../etc/shadow",
			expectedErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := SanitizeArchivePath(tc.basedir, tc.filepath)
			if tc.expectedErr {
				assert.ErrorContains(t, err, "content filepath is tainted")
			} else if assert.NoError(t, err, res) {
				assert.Equal(t, tc.expected, res)
			}
		})
	}
}
