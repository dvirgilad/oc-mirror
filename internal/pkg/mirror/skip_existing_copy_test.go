package mirror

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/static"
	ggcrtypes "github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/stretchr/testify/require"
	"go.podman.io/image/v5/copy"
	"go.podman.io/image/v5/signature"
	"go.podman.io/image/v5/types"
)

const cosignPayloadType = "application/vnd.dev.cosign.simplesigning.v1+json"

// copyCounter stands in for copy.Image and counts how often a copy was really requested.
type copyCounter struct{ calls int }

func (c *copyCounter) CopyImage(context.Context, *signature.PolicyContext, types.ImageReference, types.ImageReference, *copy.Options) ([]byte, error) {
	c.calls++
	return nil, nil
}

// skipRegistry is an in-memory registry that can be told to lose content.
type skipRegistry struct {
	host string
	lost string // URL path answered with 404
}

func newSkipRegistry(t *testing.T) *skipRegistry {
	t.Helper()
	s := &skipRegistry{}
	reg := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.lost != "" && r.URL.Path == s.lost {
			http.Error(w, `{"errors":[{"code":"BLOB_UNKNOWN","message":"blob unknown"}]}`, http.StatusNotFound)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	s.host = strings.TrimPrefix(srv.URL, "http://")
	return s
}

func (s *skipRegistry) ref(t *testing.T, repoTag string) name.Tag {
	t.Helper()
	r, err := name.NewTag(s.host+"/"+repoTag, name.Insecure)
	require.NoError(t, err)
	return r
}

func (s *skipRegistry) push(t *testing.T, repoTag string, img v1.Image) {
	t.Helper()
	require.NoError(t, remote.Write(s.ref(t, repoTag), img))
}

// sign attaches one cosign signature per payload to digest d in repo.
func (s *skipRegistry) sign(t *testing.T, repo string, d v1.Hash, payloads ...string) {
	t.Helper()
	img := mutate.ConfigMediaType(mutate.MediaType(empty.Image, ggcrtypes.OCIManifestSchema1), ggcrtypes.OCIConfigJSON)
	for _, p := range payloads {
		var err error
		img, err = mutate.Append(img, mutate.Addendum{Layer: static.NewLayer([]byte(p), cosignPayloadType)})
		require.NoError(t, err)
	}
	s.push(t, repo+":"+strings.Replace(d.String(), ":", "-", 1)+".sig", img)
}

func skipCopyOptions(t *testing.T) *CopyOptions {
	t.Helper()
	global := &GlobalOptions{WorkingDir: t.TempDir()}
	_, shared := SharedImageFlags()
	_, deprecated := DeprecatedTLSVerifyFlags()
	_, src := ImageSrcFlags(global, shared, deprecated, "src-", "screds")
	_, dest := ImageDestFlags(global, shared, deprecated, "dest-", "dcreds")
	_, retryOpts := RetryFlags()
	src.TlsVerify, dest.TlsVerify = false, false
	return &CopyOptions{
		Global: global, SrcImage: src, DestImage: dest, RetryOpts: retryOpts,
		MultiArch: "all", PreserveDigests: true, SkipExisting: true,
		LocalStorageFQDN: "localhost:55000", Stdout: io.Discard,
	}
}

func TestCopySkipsOnlyCompleteImages(t *testing.T) {
	img, err := random.Image(256, 2)
	require.NoError(t, err)
	imgDigest, err := img.Digest()
	require.NoError(t, err)
	child, err := random.Image(128, 1)
	require.NoError(t, err)
	childDigest, err := child.Digest()
	require.NoError(t, err)
	index := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, ggcrtypes.OCIImageIndex),
		mutate.IndexAddendum{Add: child, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}})
	indexDigest, err := index.Digest()
	require.NoError(t, err)
	layers, err := img.Layers()
	require.NoError(t, err)
	layerDigest, err := layers[0].Digest()
	require.NoError(t, err)

	tests := []struct {
		name     string
		digest   v1.Hash
		prepare  func(t *testing.T, s *skipRegistry, opts *CopyOptions)
		wantCopy bool
	}{
		{"unsigned image present", imgDigest, nil, false},
		{"policy enforced", imgDigest, func(t *testing.T, _ *skipRegistry, opts *CopyOptions) {
			t.Helper()
			opts.Global.SecurePolicy = true
			opts.Global.PolicyPath = filepath.Join(t.TempDir(), "policy.json")
			require.NoError(t, os.WriteFile(opts.Global.PolicyPath, []byte(`{"default":[{"type":"reject"}]}`), 0o600))
		}, true},
		{"signature missing at destination", imgDigest, func(t *testing.T, s *skipRegistry, _ *CopyOptions) {
			t.Helper()
			s.sign(t, "src/img", imgDigest, "one")
		}, true},
		{"signature present at destination", imgDigest, func(t *testing.T, s *skipRegistry, _ *CopyOptions) {
			t.Helper()
			s.sign(t, "src/img", imgDigest, "one")
			s.sign(t, "dst/img", imgDigest, "one")
		}, false},
		{"second signature added at source", imgDigest, func(t *testing.T, s *skipRegistry, _ *CopyOptions) {
			t.Helper()
			s.sign(t, "src/img", imgDigest, "one", "two")
			s.sign(t, "dst/img", imgDigest, "one")
		}, true},
		{"signature missing but not wanted", imgDigest, func(t *testing.T, s *skipRegistry, opts *CopyOptions) {
			t.Helper()
			s.sign(t, "src/img", imgDigest, "one")
			opts.RemoveSignatures = true
		}, false},
		{"unsigned list present", indexDigest, nil, false},
		{"signature of a list instance missing", indexDigest, func(t *testing.T, s *skipRegistry, _ *CopyOptions) {
			t.Helper()
			s.sign(t, "src/img", childDigest, "one")
		}, true},
		{"source mirrors serve digests only", imgDigest, func(t *testing.T, s *skipRegistry, opts *CopyOptions) {
			t.Helper()
			// Signatures are found by tag, so the mirror serving the image can't be asked for them.
			conf := fmt.Sprintf("[[registry]]\nlocation = %q\nmirror-by-digest-only = true\n[[registry.mirror]]\nlocation = %q\n",
				s.host+"/src", s.host+"/mirror")
			opts.Global.RegistriesConfPath = filepath.Join(t.TempDir(), "registries.conf")
			require.NoError(t, os.WriteFile(opts.Global.RegistriesConfPath, []byte(conf), 0o600))
		}, true},
		{"cache complete", imgDigest, func(_ *testing.T, s *skipRegistry, opts *CopyOptions) {
			opts.LocalStorageFQDN = s.host
		}, false},
		{"cache lost a layer", imgDigest, func(_ *testing.T, s *skipRegistry, opts *CopyOptions) {
			opts.LocalStorageFQDN = s.host
			s.lost = "/v2/dst/img/blobs/" + layerDigest.String()
		}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newSkipRegistry(t)
			for _, repo := range []string{"src/img", "dst/img"} {
				s.push(t, repo+":"+imgDigest.Hex, img)
				require.NoError(t, remote.WriteIndex(s.ref(t, repo+":"+indexDigest.Hex), index))
			}
			opts := skipCopyOptions(t)
			if tt.prepare != nil {
				tt.prepare(t, s, opts)
			}
			counter := &copyCounter{}
			err := New(counter, nil).Run(t.Context(), "docker://"+s.host+"/src/img@"+tt.digest.String(),
				"docker://"+s.host+"/dst/img:"+tt.digest.Hex, CopyMode, opts)
			require.NoError(t, err)
			require.Equal(t, tt.wantCopy, counter.calls > 0, "copy requested")
		})
	}
}
