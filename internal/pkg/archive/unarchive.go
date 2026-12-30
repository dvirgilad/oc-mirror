package archive

import (
	"archive/tar"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/vbauerster/mpb/v8/decor"
	"golang.org/x/sync/errgroup"

	tarutils "github.com/openshift/oc-mirror/v2/internal/pkg/archive/utils"
	"github.com/openshift/oc-mirror/v2/internal/pkg/localstorage"
)

type MirrorUnArchiver struct {
	UnArchiver
	workingDir   string
	cacheDir     string
	archiveFiles []string
	background   *backgroundExtraction
}

// backgroundExtraction is the extraction of the blobs, which are nearly all of the archive.
type backgroundExtraction struct {
	chunks []*os.File
	group  errgroup.Group
}

const mirrorTarRegex = archiveFilePrefix + "_[0-9]{6}\\.tar"

func NewArchiveExtractor(archivePath, workingDir, cacheDir string) (MirrorUnArchiver, error) {
	ae := MirrorUnArchiver{
		workingDir: workingDir,
		cacheDir:   cacheDir,
		background: &backgroundExtraction{},
	}
	files, err := os.ReadDir(archivePath)
	if err != nil {
		return MirrorUnArchiver{}, err
	}

	rxp := regexp.MustCompile(mirrorTarRegex)
	for _, chunk := range files {
		if rxp.MatchString(chunk.Name()) {
			ae.archiveFiles = append(ae.archiveFiles, filepath.Join(archivePath, chunk.Name()))
		}
	}
	if len(ae.archiveFiles) == 0 {
		return MirrorUnArchiver{}, fmt.Errorf("no tar archives matching %q found in %q", mirrorTarRegex, archivePath)
	}
	return ae, nil
}

// Unarchive extracts:
// * docker/v2* to cacheDir
// * working-dir to workingDir
func (o MirrorUnArchiver) Unarchive() error {
	// make sure workingDir exists
	if err := os.MkdirAll(o.workingDir, 0755); err != nil {
		return fmt.Errorf("unable to create working dir %q: %w", o.workingDir, err)
	}
	// make sure cacheDir exists
	if err := os.MkdirAll(o.cacheDir, 0755); err != nil {
		return fmt.Errorf("unable to create cache dir %q: %w", o.cacheDir, err)
	}

	files, err := o.filesToExtract()
	if err != nil {
		return err
	}
	blobs, others := []archivedFile{}, []archivedFile{}
	var blobsSize int64
	for _, file := range files {
		if file.blobDigest() != "" {
			blobs = append(blobs, file)
			blobsSize += file.header.Size
		} else {
			others = append(others, file)
		}
	}
	var group errgroup.Group
	group.SetLimit(extractWorkers)
	for _, file := range others {
		group.Go(file.extract)
	}
	if err := group.Wait(); err != nil {
		return err //nolint:wrapcheck // the errors are ours
	}
	// FIXME: replace this by a proper log call
	fmt.Printf("Extracting %d blobs (% .1f) in the background\n", len(blobs), decor.SizeB1024(blobsSize))
	o.extractInBackground(blobs)
	return nil
}

func (o MirrorUnArchiver) extractInBackground(blobs []archivedFile) {
	for _, blob := range blobs {
		localstorage.AddPending(blob.dest, localstorage.PendingFile{
			Content: blob.chunk, Offset: blob.offset, Size: blob.header.Size, ModTime: blob.header.ModTime,
		})
	}
	next := make(chan archivedFile, len(blobs))
	for _, blob := range blobs {
		next <- blob
	}
	close(next)
	for range extractWorkers {
		o.background.group.Go(func() error {
			for blob := range next {
				if err := blob.extract(); err != nil {
					return err // the registry goes on serving it from the archive
				}
				localstorage.Extracted(blob.dest)
			}
			return nil
		})
	}
}

// Wait implements UnArchiver.
func (o MirrorUnArchiver) Wait() error {
	err := o.background.group.Wait()
	for _, chunk := range o.background.chunks {
		chunk.Close()
	}
	o.background.chunks = nil
	if err != nil {
		return fmt.Errorf("unable to extract the archive to the cache: %w", err)
	}
	return nil
}

// extractWorkers is how many files are extracted at the same time. More rarely helps, because
// the disk is the limit, and makes rotating disks seek.
const extractWorkers = 4

// archivedFile is a file to extract from an archive chunk.
type archivedFile struct {
	chunk  io.ReaderAt
	header *tar.Header
	offset int64
	dest   string
}

// filesToExtract opens all chunks, which stay open until Wait, and lists their files.
func (o MirrorUnArchiver) filesToExtract() ([]archivedFile, error) {
	var files []archivedFile
	index := map[string]int{}
	for i, chunkPath := range o.archiveFiles {
		// FIXME: replace this by a proper log call
		fmt.Printf("Extracting chunk file (%d / %d): %s\n", i+1, len(o.archiveFiles), chunkPath)
		chunk, err := os.Open(chunkPath)
		if err != nil {
			return nil, fmt.Errorf("unable to open chunk tar file: %w", err)
		}
		o.background.chunks = append(o.background.chunks, chunk)
		stat, err := chunk.Stat()
		if err != nil {
			return nil, fmt.Errorf("failed to access %q: %w", chunkPath, err)
		}
		if stat.Size() == 0 {
			return nil, fmt.Errorf("empty archive file %q", chunkPath)
		}
		inChunk, err := o.filesInChunk(chunk)
		if err != nil {
			return nil, err
		}
		for _, file := range inChunk {
			if i, ok := index[file.dest]; ok {
				files[i] = file // the last one wins, as when extracting in order
				continue
			}
			index[file.dest] = len(files)
			files = append(files, file)
		}
	}
	return files, nil
}

// filesInChunk reads the headers of the chunk. The tar reader seeks past the contents.
func (o MirrorUnArchiver) filesInChunk(chunk *os.File) ([]archivedFile, error) {
	var files []archivedFile
	reader := tar.NewReader(chunk)
	for {
		header, err := reader.Next()
		if errors.Is(err, io.EOF) {
			return files, nil
		}
		if err != nil {
			return nil, fmt.Errorf("error reading archive %s: %w", chunk.Name(), err)
		}
		dest, err := o.destination(header)
		if err != nil {
			return nil, err
		}
		if dest == "" {
			continue
		}
		offset, err := chunk.Seek(0, io.SeekCurrent)
		if err != nil {
			return nil, fmt.Errorf("error reading archive %s: %w", chunk.Name(), err)
		}
		files = append(files, archivedFile{chunk: chunk, header: header, offset: offset, dest: dest})
	}
}

// destination returns where to extract the file to, or "" for entries to ignore.
func (o MirrorUnArchiver) destination(header *tar.Header) (string, error) {
	// taking only files into account because we are considering that all
	// parent folders will be created recursively, and that, to the best of
	// our knowledge the archive doesn't include any symbolic links
	if header.Typeflag != tar.TypeReg {
		return "", nil
	}
	// for the moment we ignore imageSetConfig that is included in the tar
	// as well as any other files that are not working-dir or cache
	switch {
	case strings.Contains(header.Name, workingDirectory):
		return tarutils.SanitizeArchivePath(filepath.Dir(o.workingDir), header.Name) //nolint:wrapcheck // names the file already
	case strings.Contains(header.Name, cacheFilePrefix):
		return tarutils.SanitizeArchivePath(o.cacheDir, header.Name) //nolint:wrapcheck // names the file already
	default:
		return "", nil
	}
}

func (f archivedFile) extract() error {
	if f.blobPresent() {
		return nil
	}
	content := io.NewSectionReader(f.chunk, f.offset, f.header.Size)
	return tarutils.WriteFile(f.dest, content, f.header.FileInfo().Mode(), f.header.Size) //nolint:wrapcheck // names the file already
}

// blobPattern matches the content of a blob in the cache, which is named after its digest.
var blobPattern = regexp.MustCompile(`docker/registry/v2/blobs/sha256/[0-9a-f]{2}/([0-9a-f]{64})/data$`)

// blobDigest returns the hexadecimal digest of a blob, or "" if the file isn't a blob.
func (f archivedFile) blobDigest() string {
	if match := blobPattern.FindStringSubmatch(filepath.ToSlash(f.header.Name)); match != nil {
		return match[1]
	}
	return ""
}

// blobPresent reports whether an earlier run extracted this blob already. The content is
// checked, so that extracting an archive again repairs a damaged cache.
func (f archivedFile) blobPresent() bool {
	want := f.blobDigest()
	if want == "" {
		return false
	}
	info, err := os.Stat(f.dest)
	if err != nil || info.Size() != f.header.Size {
		return false
	}
	file, err := os.Open(f.dest)
	if err != nil {
		return false
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := tarutils.Copy(hash, file); err != nil {
		return false
	}
	return hex.EncodeToString(hash.Sum(nil)) == want
}
