package operator

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"time"

	"github.com/operator-framework/operator-registry/alpha/declcfg"
)

const indexIgnoreFilename = ".indexignore"

// LoadPackagesFS loads from a file-based catalog only the objects that belong to
// the given packages: their olm.package, channels, bundles, deprecations and any
// other object whose package field names one of them.
//
// Decoding a full catalog is the slowest part of reading it, because every
// object is unmarshalled, re-encoded and type-checked. A file that does not
// contain any of the package names as a literal string cannot hold an object of
// those packages, so it is handed to the decoder as an empty file and never
// parsed. Package names are restricted to characters that neither JSON nor YAML
// encoders escape, so the literal check is safe for catalogs written by opm.
//
// Objects that belong to no package (Others with an empty package field) are
// not returned. Callers that need them, such as the mirror filter, must load the
// full catalog instead.
func LoadPackagesFS(ctx context.Context, fsys fs.FS, packages []string) (*declcfg.DeclarativeConfig, error) {
	if len(packages) == 0 {
		return nil, fmt.Errorf("no packages requested")
	}
	want := make(map[string]struct{}, len(packages))
	needles := make([][]byte, 0, len(packages))
	for _, p := range packages {
		want[p] = struct{}{}
		needles = append(needles, []byte(p))
	}

	var (
		mu    sync.Mutex
		metas []*declcfg.Meta
	)
	err := declcfg.WalkMetasFS(ctx, packageFilterFS{fsys: fsys, needles: needles}, func(path string, meta *declcfg.Meta, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if !metaBelongsTo(meta, want) {
			return nil
		}
		mu.Lock()
		metas = append(metas, meta)
		mu.Unlock()
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to load catalog config: %w", err)
	}
	return declcfg.LoadSlice(metas)
}

func metaBelongsTo(meta *declcfg.Meta, want map[string]struct{}) bool {
	if meta == nil {
		return false
	}
	if meta.Schema == declcfg.SchemaPackage {
		_, ok := want[meta.Name]
		return ok
	}
	_, ok := want[meta.Package]
	return ok
}

// packageFilterFS serves a file-based catalog, replacing with an empty file
// every catalog file that does not mention any of the needles. Directories and
// .indexignore files are passed through unchanged, so walking and ignore rules
// behave exactly as on the underlying filesystem.
type packageFilterFS struct {
	fsys    fs.FS
	needles [][]byte
}

func (p packageFilterFS) ReadDir(name string) ([]fs.DirEntry, error) {
	return fs.ReadDir(p.fsys, name)
}

func (p packageFilterFS) Stat(name string) (fs.FileInfo, error) {
	return fs.Stat(p.fsys, name)
}

func (p packageFilterFS) Open(name string) (fs.File, error) {
	f, err := p.fsys.Open(name)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, err
	}
	if info.IsDir() || info.Name() == indexIgnoreFilename {
		return f, nil
	}
	data, err := io.ReadAll(f)
	f.Close()
	if err != nil {
		return nil, err
	}
	if !containsAny(data, p.needles) {
		data = nil
	}
	return &memFile{Reader: bytes.NewReader(data), info: memFileInfo{FileInfo: info, size: int64(len(data))}}, nil
}

func containsAny(data []byte, needles [][]byte) bool {
	for _, n := range needles {
		if bytes.Contains(data, n) {
			return true
		}
	}
	return false
}

type memFile struct {
	*bytes.Reader
	info fs.FileInfo
}

func (m *memFile) Stat() (fs.FileInfo, error) { return m.info, nil }
func (m *memFile) Close() error               { return nil }

type memFileInfo struct {
	fs.FileInfo
	size int64
}

func (m memFileInfo) Size() int64        { return m.size }
func (m memFileInfo) ModTime() time.Time { return m.FileInfo.ModTime() }
