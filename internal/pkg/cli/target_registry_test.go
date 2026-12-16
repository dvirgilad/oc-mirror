package cli

import (
	"testing"

	"github.com/openshift/oc-mirror/v2/internal/pkg/api/v2alpha1"
)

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
	got, skipped, err := retargetImages(images, "localhost:55000", "docker://mirror.lab:8443/ocp/", 0)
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

	nested, _, err := retargetImages(images[:1], "localhost:55000", "docker://mirror.lab:8443/ocp", 2)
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
