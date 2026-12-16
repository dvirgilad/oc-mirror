package mirror

import (
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/opencontainers/go-digest"
	"go.podman.io/image/v5/copy"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/manifest"
	"go.podman.io/image/v5/types"
)

// alreadyMirrored reports whether destRef already holds the image that srcRef pins by digest,
// together with every list instance this copy would select. When it does, copying again
// would only re-read the source manifest and re-check every blob, which costs at least one
// round trip to the source registry per image and is most of the time of a repeat run.
//
// It answers false whenever it cannot be sure: the source is not pinned by digest, the
// destination is not a registry, the copy would change the image (signing, encryption, a
// forced manifest format, artifact removal, or not preserving digests), the selection of
// list instances is the host's own platform, or any lookup fails.
func alreadyMirrored(ctx context.Context, srcRef, destRef types.ImageReference, destCtx *types.SystemContext, co *copy.Options, opts *CopyOptions) bool {
	if !canSkipExisting(srcRef, destRef, co, opts) {
		return false
	}
	want, ok := sourceDigest(srcRef, opts)
	if !ok {
		return false
	}
	ok, err := destinationHasImage(ctx, destRef, destCtx, want, co)
	if err != nil {
		return false
	}
	return ok
}

func canSkipExisting(srcRef, destRef types.ImageReference, co *copy.Options, opts *CopyOptions) bool {
	if !opts.SkipExisting || !co.PreserveDigests {
		return false
	}
	if co.SignBy != "" || co.SignBySigstorePrivateKeyFile != "" || co.ForceManifestMIMEType != "" ||
		len(opts.EncryptionKeys) > 0 || len(opts.DecryptionKeys) > 0 || opts.RemoveOciArtifacts != "" {
		return false
	}
	if srcRef.Transport().Name() != docker.Transport.Name() || destRef.Transport().Name() != docker.Transport.Name() {
		return false
	}
	_, ok := sourceDigest(srcRef, opts)
	return ok
}

// cacheDigestTag is how oc-mirror's local cache tags an image it stored by digest
// (image.ImageSpec.CacheTag): the digest with ':' replaced by '-'.
var cacheDigestTag = regexp.MustCompile(`^sha256-([0-9a-f]{64})$`)

// sourceDigest returns the manifest digest the source reference pins: its digest, or,
// for an image in oc-mirror's own cache (the source of disk-to-mirror pushes), the digest
// its cache tag encodes. Copies into the cache preserve digests, so the two match.
func sourceDigest(srcRef types.ImageReference, opts *CopyOptions) (digest.Digest, bool) {
	named := srcRef.DockerReference()
	if named == nil {
		return "", false
	}
	if c, ok := named.(reference.Canonical); ok {
		return c.Digest(), true
	}
	if opts.LocalStorageFQDN == "" || reference.Domain(named) != opts.LocalStorageFQDN {
		return "", false
	}
	tagged, ok := named.(reference.Tagged)
	if !ok {
		return "", false
	}
	m := cacheDigestTag.FindStringSubmatch(tagged.Tag())
	if m == nil {
		return "", false
	}
	d := digest.NewDigestFromEncoded(digest.SHA256, m[1])
	return d, d.Validate() == nil
}

var errInstanceMissing = errors.New("list instance missing at destination")

func destinationHasImage(ctx context.Context, destRef types.ImageReference, destCtx *types.SystemContext, want digest.Digest, co *copy.Options) (bool, error) {
	src, err := destRef.NewImageSource(ctx, destCtx)
	if err != nil {
		return false, err
	}
	defer src.Close()

	blob, mimeType, err := src.GetManifest(ctx, nil)
	if err != nil {
		return false, err
	}
	got, err := manifest.Digest(blob)
	if err != nil {
		return false, err
	}
	if got != want {
		return false, nil
	}
	if !manifest.MIMETypeIsMultiImage(mimeType) {
		// A registry only accepts an image manifest once all of its blobs are present.
		return true, nil
	}

	instances, err := selectedInstances(blob, mimeType, co)
	if err != nil {
		return false, err
	}
	for _, d := range instances {
		if _, _, err := src.GetManifest(ctx, &d); err != nil {
			return false, fmt.Errorf("%w: %s: %w", errInstanceMissing, d, err)
		}
	}
	return true, nil
}

// selectedInstances returns the list instances that copy.Image would copy with co.
// A registry can hold a list whose instances are missing (copies filtered by platform
// keep the original list), so each selected instance has to be checked.
func selectedInstances(blob []byte, mimeType string, co *copy.Options) ([]digest.Digest, error) {
	list, err := manifest.ListFromBlob(blob, mimeType)
	if err != nil {
		return nil, err
	}
	switch co.ImageListSelection {
	case copy.CopyAllImages:
		return list.Instances(), nil
	case copy.CopySpecificImages:
		if len(co.Instances) > 0 {
			return nil, errors.New("explicit instance selection is not supported")
		}
		var out []digest.Digest
		matched := make([]bool, len(co.InstancePlatforms))
		for _, d := range list.Instances() {
			inst, err := list.Instance(d)
			if err != nil {
				return nil, err
			}
			p := inst.ReadOnly.Platform
			if p == nil {
				continue
			}
			selected := false
			for i, f := range co.InstancePlatforms {
				if f.OS == p.OS && f.Architecture == p.Architecture {
					matched[i] = true
					selected = true
				}
			}
			if selected {
				out = append(out, d)
			}
		}
		// A requested platform the list lacks makes the copy fail or retry; leave that to it.
		for i, ok := range matched {
			if !ok {
				return nil, fmt.Errorf("no instance for platform %s/%s", co.InstancePlatforms[i].OS, co.InstancePlatforms[i].Architecture)
			}
		}
		return out, nil
	default:
		// CopySystemImage depends on the host; let the copy decide.
		return nil, errors.New("host platform selection")
	}
}
