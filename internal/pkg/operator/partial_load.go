package operator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sync"
	"time"

	"github.com/operator-framework/operator-registry/alpha/declcfg"
	"k8s.io/apimachinery/pkg/util/yaml"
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
// not returned. Callers that need them, such as the mirror filter, must use
// loadPackagesForFilter instead.
func LoadPackagesFS(ctx context.Context, fsys fs.FS, packages []string) (*declcfg.DeclarativeConfig, error) {
	return loadPackages(ctx, fsys, packages, false)
}

// loadPackagesForFilter loads everything that the mirror filter keeps when it is
// configured with the given packages: the objects of those packages and the
// objects that belong to no package. Filtering the result gives the same catalog
// as filtering the full one.
func loadPackagesForFilter(ctx context.Context, fsys fs.FS, packages []string) (*declcfg.DeclarativeConfig, error) {
	return loadPackages(ctx, fsys, packages, true)
}

func loadPackages(ctx context.Context, fsys fs.FS, packages []string, withUnpackaged bool) (*declcfg.DeclarativeConfig, error) {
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
	err := declcfg.WalkMetasFS(ctx, packageFilterFS{fsys: fsys, needles: needles, withUnpackaged: withUnpackaged}, func(path string, meta *declcfg.Meta, err error) error {
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		if !metaBelongsTo(meta, want) && (!withUnpackaged || !isUnpackaged(meta.Schema, meta.Package)) {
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

// isUnpackaged reports whether an object belongs to no package, which only the
// schemas that OLM doesn't define allow.
func isUnpackaged(schema, pkg string) bool {
	switch schema {
	case declcfg.SchemaPackage, declcfg.SchemaChannel, declcfg.SchemaBundle, declcfg.SchemaDeprecation:
		return false
	default:
		return pkg == ""
	}
}

// hasUnpackaged reports whether a catalog file has objects that belong to no
// package. It reads only the two fields that tell, which is much faster than
// decoding the objects. Files it can't read count as having some, so that the
// decoder reports what is wrong with them.
func hasUnpackaged(data []byte) bool {
	dec := yaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
	for {
		var meta struct {
			Schema  string `json:"schema"`
			Package string `json:"package"`
		}
		err := dec.Decode(&meta)
		if errors.Is(err, io.EOF) {
			return false
		}
		if err != nil || isUnpackaged(meta.Schema, meta.Package) {
			return true
		}
	}
}

// packageFilterFS serves a file-based catalog, replacing with an empty file
// every catalog file that does not mention any of the needles and, if
// withUnpackaged is set, has no objects without a package. Directories and
// .indexignore files are passed through unchanged, so walking and ignore rules
// behave exactly as on the underlying filesystem.
type packageFilterFS struct {
	fsys           fs.FS
	needles        [][]byte
	withUnpackaged bool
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
	if !containsAny(data, p.needles) && (!p.withUnpackaged || !hasUnpackaged(data)) {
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
