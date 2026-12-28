package mirror

import (
	"context"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	ggcrtypes "github.com/google/go-containerregistry/pkg/v1/types"
	"go.podman.io/image/v5/copy"
	"go.podman.io/image/v5/transports/alltransports"
	"go.podman.io/image/v5/types"
)

type skipFixture struct {
	host     string
	imgDgst  string
	idxDgst  string
	sparse   string // digest of an index pushed with only its amd64 child
	destCtx  *types.SystemContext
	baseOpts CopyOptions
}

func newSkipFixture(t *testing.T) skipFixture {
	t.Helper()
	hidden := new(string)
	reg := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if *hidden != "" && r.URL.Path == *hidden {
			http.Error(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","message":"manifest unknown"}]}`, http.StatusNotFound)
			return
		}
		reg.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	host := strings.TrimPrefix(srv.URL, "http://")

	put := func(ref string, img v1.Image) string {
		t.Helper()
		r, err := name.ParseReference(host+"/"+ref, name.Insecure)
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(r, img); err != nil {
			t.Fatal(err)
		}
		d, err := img.Digest()
		if err != nil {
			t.Fatal(err)
		}
		return d.String()
	}
	img, err := random.Image(256, 2)
	if err != nil {
		t.Fatal(err)
	}
	f := skipFixture{host: host}
	f.imgDgst = put("dst/single:present", img)
	put("src/img:present", img) // the source repository, asked for signatures

	platformImg := func(arch string) v1.Image {
		i, err := random.Image(128, 1)
		if err != nil {
			t.Fatal(err)
		}
		cf, err := i.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		cf.OS, cf.Architecture = "linux", arch
		i, err = mutate.ConfigFile(i, cf)
		if err != nil {
			t.Fatal(err)
		}
		return i
	}
	amd, arm := platformImg("amd64"), platformImg("arm64")
	idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, ggcrtypes.OCIImageIndex),
		mutate.IndexAddendum{Add: amd, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "amd64"}}},
		mutate.IndexAddendum{Add: arm, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: "arm64"}}},
	)
	full, err := name.ParseReference(host+"/dst/multi:full", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(full, idx); err != nil {
		t.Fatal(err)
	}
	d, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	f.idxDgst = d.String()

	// The same list in another repo, with its arm64 instance hidden below: a platform-filtered
	// copy leaves such a sparse list in a registry that doesn't validate list children.
	sparse, err := name.ParseReference(host+"/dst/sparse:list", name.Insecure)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(sparse, idx); err != nil {
		t.Fatal(err)
	}
	armDgst, err := arm.Digest()
	if err != nil {
		t.Fatal(err)
	}
	*hidden = "/v2/dst/sparse/manifests/" + armDgst.String()
	f.sparse = f.idxDgst

	f.destCtx = &types.SystemContext{DockerInsecureSkipTLSVerify: types.OptionalBoolTrue}
	f.baseOpts = CopyOptions{SkipExisting: true}
	return f
}

func TestAlreadyMirrored(t *testing.T) {
	f := newSkipFixture(t)
	ctx := context.Background()
	ref := func(s string) types.ImageReference {
		t.Helper()
		r, err := alltransports.ParseImageName(s)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	src := func(d string) types.ImageReference { return ref("docker://" + f.host + "/src/img@" + d) }
	dst := func(repoTag string) types.ImageReference { return ref("docker://" + f.host + "/" + repoTag) }
	all := &copy.Options{SourceCtx: f.destCtx, PreserveDigests: true, ImageListSelection: copy.CopyAllImages}
	amdOnly := &copy.Options{SourceCtx: f.destCtx, PreserveDigests: true, ImageListSelection: copy.CopySpecificImages,
		InstancePlatforms: []copy.InstancePlatformFilter{{OS: "linux", Architecture: "amd64"}}}
	s390 := &copy.Options{SourceCtx: f.destCtx, PreserveDigests: true, ImageListSelection: copy.CopySpecificImages,
		InstancePlatforms: []copy.InstancePlatformFilter{{OS: "linux", Architecture: "amd64"}, {OS: "linux", Architecture: "s390x"}}}
	system := &copy.Options{SourceCtx: f.destCtx, PreserveDigests: true, ImageListSelection: copy.CopySystemImage}
	opts := f.baseOpts
	off := CopyOptions{}
	artifacts := CopyOptions{SkipExisting: true, RemoveOciArtifacts: "all"}
	cacheOpts := CopyOptions{SkipExisting: true, LocalStorageFQDN: f.host}
	cacheTag := func(d string) string { return strings.Replace(d, ":", "-", 1) }

	tests := []struct {
		name string
		src  types.ImageReference
		dst  types.ImageReference
		co   *copy.Options
		opts *CopyOptions
		want bool
	}{
		{"image present", src(f.imgDgst), dst("dst/single:present"), all, &opts, true},
		{"tag missing", src(f.imgDgst), dst("dst/single:absent"), all, &opts, false},
		{"different digest at tag", src(f.idxDgst), dst("dst/single:present"), all, &opts, false},
		{"list with all instances", src(f.idxDgst), dst("dst/multi:full"), all, &opts, true},
		{"list missing an instance, all wanted", src(f.sparse), dst("dst/sparse:list"), all, &opts, false},
		{"list missing an instance, only present one wanted", src(f.sparse), dst("dst/sparse:list"), amdOnly, &opts, true},
		{"platform the list lacks", src(f.idxDgst), dst("dst/multi:full"), s390, &opts, false},
		{"host platform selection", src(f.idxDgst), dst("dst/multi:full"), system, &opts, false},
		{"flag off", src(f.imgDgst), dst("dst/single:present"), all, &off, false},
		{"artifact removal changes the image", src(f.imgDgst), dst("dst/single:present"), all, &artifacts, false},
		{"digests not preserved", src(f.imgDgst), dst("dst/single:present"), &copy.Options{SourceCtx: f.destCtx, ImageListSelection: copy.CopyAllImages}, &opts, false},
		{"source by tag", ref("docker://quay.example/src/img:latest"), dst("dst/single:present"), all, &opts, false},
		{"push from cache, present", ref("docker://" + f.host + "/src/img:" + cacheTag(f.imgDgst)), dst("dst/single:present"), all, &cacheOpts, true},
		{"push from cache, missing", ref("docker://" + f.host + "/src/img:" + cacheTag(f.imgDgst)), dst("dst/single:absent"), all, &cacheOpts, false},
		{"push from cache, list complete", ref("docker://" + f.host + "/src/img:" + cacheTag(f.idxDgst)), dst("dst/multi:full"), all, &cacheOpts, true},
		{"push from cache, list sparse", ref("docker://" + f.host + "/src/img:" + cacheTag(f.sparse)), dst("dst/sparse:list"), all, &cacheOpts, false},
		{"digest-like tag outside the cache", ref("docker://quay.example/src/img:" + cacheTag(f.imgDgst)), dst("dst/single:present"), all, &cacheOpts, false},
		{"cache tag that isn't a digest", ref("docker://" + f.host + "/src/img:v1"), dst("dst/single:present"), all, &cacheOpts, false},
		{"destination not a registry", src(f.imgDgst), ref("oci:" + t.TempDir() + ":x"), all, &opts, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := alreadyMirrored(ctx, tt.src, tt.dst, f.destCtx, tt.co, tt.opts); got != tt.want {
				t.Fatalf("alreadyMirrored = %v, want %v", got, tt.want)
			}
		})
	}
}
