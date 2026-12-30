package archive

import (
	"archive/tar"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/oc-mirror/v2/internal/pkg/api/v2alpha1"
	"github.com/openshift/oc-mirror/v2/internal/pkg/consts"
)

type recordingHistory struct {
	mockHistory
	appended sets.Set[string]
}

func (h *recordingHistory) Append(blobs sets.Set[string]) (sets.Set[string], error) {
	h.appended = blobs
	return h.mockHistory.Append(blobs)
}

func newTestArchive(t *testing.T, dest string) (*MirrorArchive, *recordingHistory) {
	t.Helper()
	ma, err := newMirrorArchiveWithMocks(dest, defaultSegSize*segMultiplier, false)
	require.NoError(t, err)
	hist := &recordingHistory{}
	ma.history = hist
	return ma, hist
}

func testImage(name string) v2alpha1.CopyImageSchema {
	return v2alpha1.CopyImageSchema{
		Source:      consts.DockerProtocol + "registry.example/" + name,
		Destination: consts.DockerProtocol + "localhost:5000/" + name,
		Origin:      consts.DockerProtocol + "registry.example/" + name,
		Type:        v2alpha1.TypeGeneric,
	}
}

func expectNoArchive(t *testing.T, dest string) {
	t.Helper()
	files, err := os.ReadDir(dest)
	require.NoError(t, err)
	assert.Empty(t, files)
}

func TestArchiveWithBlobsAddedDuringCopies(t *testing.T) {
	images := []v2alpha1.CopyImageSchema{testImage("a:1"), testImage("b:1"), testImage("c:1")}
	schema := v2alpha1.CollectorSchema{AllImages: images}

	dest := t.TempDir()
	atOnce, wantHistory := newTestArchive(t, dest)
	require.NoError(t, atOnce.BuildArchive(t.Context(), schema, nil))
	assertContents(t, filepath.Join(dest, "mirror_000001.tar"), expectedTarContents)

	dest = t.TempDir()
	early, gotHistory := newTestArchive(t, dest)
	for _, img := range images[:2] { // c is only known to BuildArchive, like a rebuilt catalog
		early.AddImage(t.Context(), img, nil)
	}
	require.NoError(t, early.BuildArchive(t.Context(), schema, nil))
	assertContents(t, filepath.Join(dest, "mirror_000001.tar"), expectedTarContents)
	assert.Equal(t, wantHistory.appended, gotHistory.appended)
	assert.NoDirExists(t, early.unfinishedDir())
}

func TestImagesAddedDuringCopiesAreLookedUpOnce(t *testing.T) {
	ma, _ := newTestArchive(t, t.TempDir())
	lookups := make(chan []string, 10)
	ma.blobGatherer = funcBlobGatherer(func(_ context.Context, _ string, platforms []string) (sets.Set[string], error) {
		lookups <- platforms
		return sets.New[string](), nil
	})
	img := testImage("a:1")
	ma.AddImage(t.Context(), img, []v2alpha1.InstancePlatformFilter{{OS: "linux", Architecture: "arm64"}})
	require.NoError(t, ma.BuildArchive(t.Context(), v2alpha1.CollectorSchema{AllImages: []v2alpha1.CopyImageSchema{img}}, nil))
	require.Len(t, lookups, 1)
	assert.Equal(t, []string{"linux/arm64"}, <-lookups)
}

func TestLookupErrorDuringCopiesIsLeftToBuildArchive(t *testing.T) {
	dest := t.TempDir()
	ma, hist := newTestArchive(t, dest)
	ma.blobGatherer = funcBlobGatherer(func(context.Context, string, []string) (sets.Set[string], error) {
		return nil, errors.New("no such image")
	})
	copied, notCopied := testImage("a:1"), testImage("b:1")

	ma.AddImage(t.Context(), notCopied, nil)
	err := ma.BuildArchive(t.Context(), v2alpha1.CollectorSchema{AllImages: []v2alpha1.CopyImageSchema{copied}}, nil)
	require.ErrorContains(t, err, "no such image")
	require.ErrorContains(t, err, copied.Destination)
	expectNoArchive(t, dest)
	assert.Nil(t, hist.appended)
}

func TestMissingReleaseSignatureDuringCopiesStillFails(t *testing.T) {
	for _, ignore := range []bool{false, true} {
		dest := t.TempDir()
		ma, _ := newTestArchive(t, dest)
		ma.ignoreReleaseSignature = ignore
		ma.blobGatherer = funcBlobGatherer(func(context.Context, string, []string) (sets.Set[string], error) {
			return sets.New[string](), &SignatureBlobGathererError{SigError: errors.New("manifest unknown")}
		})
		img := testImage("release:1")
		img.Type = v2alpha1.TypeOCPRelease

		ma.AddImage(t.Context(), img, nil)
		err := ma.BuildArchive(t.Context(), v2alpha1.CollectorSchema{AllImages: []v2alpha1.CopyImageSchema{img}}, nil)
		if ignore {
			require.NoError(t, err)
			assert.FileExists(t, filepath.Join(dest, "mirror_000001.tar"))
			continue
		}
		var archiveErr *ArchiveError
		require.ErrorAs(t, err, &archiveErr)
		expectNoArchive(t, dest)
	}
}

func TestDiscardLeavesNothing(t *testing.T) {
	dest := t.TempDir()
	ma, hist := newTestArchive(t, dest)
	for _, name := range []string{"a:1", "b:1", "c:1"} {
		ma.AddImage(t.Context(), testImage(name), nil)
	}
	require.NoError(t, ma.Discard())
	expectNoArchive(t, dest)
	assert.Nil(t, hist.appended)
}

func TestArchiveIgnoresFilesOfAnInterruptedRun(t *testing.T) {
	dest := t.TempDir()
	ma, _ := newTestArchive(t, dest)
	leftover := filepath.Join(ma.unfinishedDir(), "mirror_000007.tar")
	require.NoError(t, os.WriteFile(leftover, []byte("partial"), 0o600))

	img := testImage("a:1")
	ma.AddImage(t.Context(), img, nil)
	require.NoError(t, ma.BuildArchive(t.Context(), v2alpha1.CollectorSchema{AllImages: []v2alpha1.CopyImageSchema{img}}, nil))
	files, err := os.ReadDir(dest)
	require.NoError(t, err)
	require.Len(t, files, 1)
	assert.Equal(t, "mirror_000001.tar", files[0].Name())
}

func writeTar(t *testing.T, path string, files ...[2]string) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err)
	defer f.Close()
	w := tar.NewWriter(f)
	for _, file := range files {
		require.NoError(t, w.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: file[0], Mode: 0o644, Size: int64(len(file[1]))}))
		_, err := w.Write([]byte(file[1]))
		require.NoError(t, err)
	}
	require.NoError(t, w.Close())
}

func expectFile(t *testing.T, path, want string) {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, want, string(content))
}

func TestUnarchiveAgain(t *testing.T) {
	const (
		// sha256 of "hello"
		blob = "docker/registry/v2/blobs/sha256/2c/2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824/data"
		link = "docker/registry/v2/repositories/a/_layers/link"
		file = "working-dir/file"
	)
	src, dst := t.TempDir(), t.TempDir()
	workingDir, cacheDir := filepath.Join(dst, "working-dir"), filepath.Join(dst, "cache")
	writeTar(t, filepath.Join(src, "mirror_000001.tar"), [2]string{blob, "hello"}, [2]string{link, "old"}, [2]string{file, "first"})
	writeTar(t, filepath.Join(src, "mirror_000002.tar"), [2]string{link, "new"}, [2]string{file, "last"})

	extract := func() {
		t.Helper()
		u, err := NewArchiveExtractor(src, workingDir, cacheDir)
		require.NoError(t, err)
		require.NoError(t, u.Unarchive())
		// These are read directly from the disk before Wait.
		expectFile(t, filepath.Join(cacheDir, link), "new")
		expectFile(t, filepath.Join(workingDir, "file"), "last")
		require.NoError(t, u.Wait())
		expectFile(t, filepath.Join(cacheDir, blob), "hello")
	}
	extract()

	before, err := os.Stat(filepath.Join(cacheDir, blob))
	require.NoError(t, err)
	extract()
	after, err := os.Stat(filepath.Join(cacheDir, blob))
	require.NoError(t, err)
	assert.Equal(t, before.ModTime(), after.ModTime(), "a blob in the cache should not be written again")

	for _, damaged := range []string{"jello", "hel"} {
		require.NoError(t, os.WriteFile(filepath.Join(cacheDir, blob), []byte(damaged), 0o600))
		extract()
	}
}

func TestUnarchiveReportsErrorsOfTheBackground(t *testing.T) {
	const blobDir = "docker/registry/v2/blobs/sha256/2c/2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824"
	src, dst := t.TempDir(), t.TempDir()
	writeTar(t, filepath.Join(src, "mirror_000001.tar"), [2]string{blobDir + "/data", "hello"})
	require.NoError(t, os.MkdirAll(filepath.Join(dst, blobDir, "data"), 0o755)) // in the way

	u, err := NewArchiveExtractor(src, filepath.Join(dst, "working-dir"), dst)
	require.NoError(t, err)
	require.NoError(t, u.Unarchive())
	require.ErrorContains(t, u.Wait(), "unable to extract the archive to the cache")
}
