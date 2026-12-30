package cli

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openshift/oc-mirror/v2/internal/pkg/api/v2alpha1"
	"github.com/openshift/oc-mirror/v2/internal/pkg/mirror"
)

func targetExecutor(t *testing.T, target string, maxNestedPaths int, platform v2alpha1.Platform) *ExecutorSchema {
	t.Helper()
	ex := &ExecutorSchema{Opts: &mirror.CopyOptions{
		Mode:             mirror.MirrorToDisk,
		LocalStorageFQDN: "localhost:55000",
		Global:           &mirror.GlobalOptions{TargetRegistry: target, MaxNestedPaths: maxNestedPaths, WorkingDir: t.TempDir()},
	}}
	ex.Config.Mirror.Platform = platform
	return ex
}

func TestValidateTargetRegistry(t *testing.T) {
	tests := []struct {
		target, dest string
		ok           bool
	}{
		{"", "file:///tmp/out", true},
		{"", "docker://reg.example:5000", true},
		{"docker://reg.example:5000", "file:///tmp/out", true},
		{"docker://reg.example:5000/mirror/ocp/", "file:///tmp/out", true},
		{"docker://reg.example:5000", "docker://reg.example:5000", false},
		{"reg.example:5000", "file:///tmp/out", false},
		{"docker://", "file:///tmp/out", false},
		{"docker://Bad Host", "file:///tmp/out", false},
	}
	for _, tt := range tests {
		err := validateTargetRegistry(tt.target, tt.dest)
		if (err == nil) != tt.ok {
			t.Errorf("validateTargetRegistry(%q, %q) = %v, want ok=%v", tt.target, tt.dest, err, tt.ok)
		}
	}
}

func TestRetargetImages(t *testing.T) {
	images := []v2alpha1.CopyImageSchema{
		{Origin: "docker://registry.redhat.io/openshift-gitops-1/gitops-rhel8@sha256:aaa", Destination: "docker://localhost:55000/openshift-gitops-1/gitops-rhel8:sha256-aaa", Type: v2alpha1.TypeOperatorRelatedImage},
		{Origin: "docker://registry.redhat.io/redhat/redhat-operator-index:v4.20", Destination: "docker://localhost:55000/redhat/redhat-operator-index:v4.20", Type: v2alpha1.TypeOperatorCatalog},
		{Origin: "docker://quay.io/x/y:1", Destination: "docker://elsewhere:5000/x/y:1", Type: v2alpha1.TypeGeneric},
		// the rebuilt catalog's cache-only entry, which disk to mirror pushes as the catalog above
		{Origin: "docker://registry.redhat.io/redhat/redhat-operator-index:v4.20", Source: "docker://localhost:55000/redhat/redhat-operator-index:5b53c446", Destination: "docker://localhost:55000/redhat/redhat-operator-index:5b53c446", Type: v2alpha1.TypeOperatorCatalog},
	}
	got, skipped, err := targetExecutor(t, "docker://mirror.lab:8443/ocp/", 0, v2alpha1.Platform{}).retargetImages(images)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"docker://mirror.lab:8443/ocp/openshift-gitops-1/gitops-rhel8:sha256-aaa",
		"docker://mirror.lab:8443/ocp/redhat/redhat-operator-index:v4.20",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d images, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i].Destination != want[i] {
			t.Errorf("image %d: destination %q, want %q", i, got[i].Destination, want[i])
		}
		if got[i].Origin != images[i].Origin || got[i].Type != images[i].Type {
			t.Errorf("image %d: origin or type changed", i)
		}
	}
	if len(skipped) != 1 || skipped[0] != "docker://elsewhere:5000/x/y:1" {
		t.Errorf("skipped = %v", skipped)
	}
	if images[0].Destination != "docker://localhost:55000/openshift-gitops-1/gitops-rhel8:sha256-aaa" {
		t.Errorf("input was modified")
	}

	nested, _, err := targetExecutor(t, "docker://mirror.lab:8443/ocp", 2, v2alpha1.Platform{}).retargetImages(images[:1])
	if err != nil {
		t.Fatal(err)
	}
	flat, err := withMaxNestedPaths([]v2alpha1.CopyImageSchema{{Destination: "docker://mirror.lab:8443/ocp/openshift-gitops-1/gitops-rhel8:sha256-aaa"}}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if nested[0].Destination != flat[0].Destination {
		t.Errorf("max nested paths: %q, want %q", nested[0].Destination, flat[0].Destination)
	}
}

func TestRetargetImagesPlatformRepositories(t *testing.T) {
	images := []v2alpha1.CopyImageSchema{
		{Origin: "quay.io/openshift-release-dev/ocp-release:4.20.8-x86_64", Destination: "docker://localhost:55000/openshift/release-images:4.20.8-x86_64", Type: v2alpha1.TypeOCPRelease},
		{Origin: "quay.io/openshift-release-dev/ocp-v4.0-art-dev@sha256:aaa", Destination: "docker://localhost:55000/openshift/release:4.20.8-x86_64-cli", Type: v2alpha1.TypeOCPReleaseContent},
		{Origin: "quay.io/x/y:1", Destination: "docker://localhost:55000/x/y:1", Type: v2alpha1.TypeGeneric},
	}
	ex := targetExecutor(t, "docker://mirror.lab:8443/quay.io", 0, v2alpha1.Platform{
		TargetImageRepo:     "openshift-release-dev/ocp-release",
		TargetComponentRepo: "openshift-release-dev/ocp-v4.0-art-dev",
	})

	got, skipped, err := ex.retargetImages(images)

	require.NoError(t, err)
	assert.Empty(t, skipped)
	require.Len(t, got, 3)
	assert.Equal(t, "docker://mirror.lab:8443/quay.io/openshift-release-dev/ocp-release:4.20.8-x86_64", got[0].Destination)
	assert.Equal(t, "docker://mirror.lab:8443/quay.io/openshift-release-dev/ocp-v4.0-art-dev:4.20.8-x86_64-cli", got[1].Destination)
	assert.Equal(t, "docker://mirror.lab:8443/quay.io/x/y:1", got[2].Destination)
}

func TestRetargetImagesFilteredCatalogByDigest(t *testing.T) {
	const (
		original = "8334499c7a2a8c949bcd773b661b906690c7a477ef245d907f5b453ba5cf0b96"
		filtered = "2c7b35e1a3b5dbd9e2c35fd448dc5106337d7a299873dd3a6f0cd8d4891ecc27"
		filter   = "5b53c446"
	)
	ex := targetExecutor(t, "docker://mirror.lab:8443", 0, v2alpha1.Platform{})
	digestDir := filepath.Join(ex.Opts.Global.WorkingDir, "operator-catalogs", "index", original, "filtered-catalogs", filter)
	require.NoError(t, os.MkdirAll(digestDir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(digestDir, "digest"), []byte(filtered), 0o600))

	got, _, err := ex.retargetImages([]v2alpha1.CopyImageSchema{{
		Origin:      "docker://registry.example/ns/index@sha256:" + original,
		Source:      "docker://registry.example/ns/index@sha256:" + original,
		Destination: "docker://localhost:55000/ns/index:sha256-" + original,
		Type:        v2alpha1.TypeOperatorCatalog,
		RebuiltTag:  filter,
	}})

	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "docker://mirror.lab:8443/ns/index:sha256-"+filtered, got[0].Destination)
}

func TestValidateTargetPlatform(t *testing.T) {
	platform := v2alpha1.Platform{TargetImageRepo: "a/b/c"}
	require.NoError(t, targetExecutor(t, "", 2, platform).validateTargetPlatform())
	require.NoError(t, targetExecutor(t, "docker://mirror.lab:8443/", 3, platform).validateTargetPlatform())
	require.ErrorContains(t, targetExecutor(t, "docker://mirror.lab:8443", 2, platform).validateTargetPlatform(), "--max-nested-paths")
}
