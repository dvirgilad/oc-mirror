package list

import (
	"archive/tar"
	"bytes"
	"io"
	stdlog "log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	clog "github.com/openshift/oc-mirror/v2/internal/pkg/log"
	"github.com/openshift/oc-mirror/v2/internal/pkg/mirror"
)

// serveCatalog serves a catalog image with a single package and returns its reference.
func serveCatalog(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(registry.New(registry.Logger(stdlog.New(io.Discard, "", 0))))
	t.Cleanup(srv.Close)
	const fbc = `{"schema":"olm.package","name":"foo","defaultChannel":"beta"}
{"schema":"olm.channel","package":"foo","name":"beta","entries":[{"name":"foo.v1.0.0"}]}
{"schema":"olm.bundle","package":"foo","name":"foo.v1.0.0","image":"example.com/foo:v1","properties":[{"type":"olm.package","value":{"packageName":"foo","version":"1.0.0"}}]}`
	var layer bytes.Buffer
	tw := tar.NewWriter(&layer)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "configs/", Typeflag: tar.TypeDir, Mode: 0o755}))
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "configs/foo.json", Mode: 0o644, Size: int64(len(fbc))}))
	_, err := tw.Write([]byte(fbc))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(layer.Bytes())), nil })
	require.NoError(t, err)
	img, err := mutate.AppendLayers(empty.Image, l)
	require.NoError(t, err)
	cf, err := img.ConfigFile()
	require.NoError(t, err)
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture = "linux", "amd64"
	cf.Config.Labels = map[string]string{"operators.operatorframework.io.index.configs.v1": "/configs"}
	img, err = mutate.ConfigFile(img, cf)
	require.NoError(t, err)
	ref := strings.TrimPrefix(srv.URL, "http://") + "/ns/catalog:v1"
	tag, err := name.ParseReference(ref, name.Insecure)
	require.NoError(t, err)
	require.NoError(t, remote.Write(tag, img))
	return ref
}

func TestLoadPackageSummariesCache(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADir, nil, 0o600))
	for _, tt := range []struct {
		name, cacheDir string
		cached         bool
	}{
		{"usable cache", t.TempDir(), true},
		{"cache dir cannot be created", notADir, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			tmp := t.TempDir()
			t.Setenv("TMPDIR", tmp)
			global := &mirror.GlobalOptions{CacheDir: tt.cacheDir, WorkingDir: t.TempDir()}
			_, shared := mirror.SharedImageFlags()
			_, deprecated := mirror.DeprecatedTLSVerifyFlags()
			_, src := mirror.ImageSrcFlags(global, shared, deprecated, "src-", "screds")
			_, dest := mirror.ImageDestFlags(global, shared, deprecated, "dest-", "dcreds")
			_, retryOpts := mirror.RetryFlags()
			src.TlsVerify = false
			opts := mirror.CopyOptions{Global: global, SrcImage: src, DestImage: dest, RetryOpts: retryOpts, MultiArch: "system", LocalStorageFQDN: "localhost:55000"}
			catalog := serveCatalog(t)

			for range 2 {
				got, err := loadPackageSummaries(t.Context(), clog.New("error"), catalog, opts)
				require.NoError(t, err)
				assert.Equal(t, []packageSummary{{Name: "foo", DefaultChannel: "beta"}}, got)
			}

			entries, err := filepath.Glob(filepath.Join(tt.cacheDir, ".oc-mirror", "catalogs", "catalog", "*", catalogCacheMarker))
			require.NoError(t, err)
			assert.Equal(t, tt.cached, len(entries) == 1, "cache entries: %v", entries)
			left, err := filepath.Glob(filepath.Join(tmp, "oc-mirror-list-*"))
			require.NoError(t, err)
			assert.Empty(t, left, "temporary extraction not removed")
		})
	}
}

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
