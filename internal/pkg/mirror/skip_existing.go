package mirror

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/docker/distribution/registry/api/errcode"
	errcodev2 "github.com/docker/distribution/registry/api/v2"
	"github.com/opencontainers/go-digest"
	imgspecv1 "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/image/v5/copy"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/docker/reference"
	"go.podman.io/image/v5/manifest"
	"go.podman.io/image/v5/pkg/blobinfocache/none"
	"go.podman.io/image/v5/pkg/sysregistriesv2"
	"go.podman.io/image/v5/types"
	"golang.org/x/sync/errgroup"
)

// alreadyMirrored reports whether destRef already holds the image that srcRef pins by digest,
// together with every list instance this copy would select and every sigstore signature the
// source has for them. When it does, copying again would only re-read the source manifest and
// re-check every blob, which costs several round trips to the source registry per image and is
// most of the time of a repeat run.
//
// It answers false whenever it cannot be sure: the source is not pinned by digest, the
// destination is not a registry, the copy would change the image (signing, encryption, a
// forced manifest format, artifact removal, or not preserving digests), the selection of
// list instances is the host's own platform, or any lookup fails.
//
// It does not evaluate the trust policy: callers must not use it when one is enforced.
func alreadyMirrored(ctx context.Context, srcRef, destRef types.ImageReference, destCtx *types.SystemContext, co *copy.Options, opts *CopyOptions) bool {
	if !canSkipExisting(srcRef, destRef, co, opts) {
		return false
	}
	want, ok := sourceDigest(srcRef, opts)
	if !ok {
		return false
	}
	// A registry only accepts a manifest once its blobs are present, but files of the local
	// cache can get lost afterwards. Copying again is what repairs it, and checking is cheap.
	checkBlobs := reference.Domain(destRef.DockerReference()) == opts.LocalStorageFQDN
	digests, err := destinationManifests(ctx, destRef, destCtx, want, co, checkBlobs)
	if err != nil {
		return false
	}
	return co.RemoveSignatures || signaturesMirrored(ctx, srcRef, destRef, destCtx, co, digests) == nil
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

// destinationManifests checks that destRef holds the manifest want and, for a list, the
// instances co selects. It returns their digests, or an error if anything is missing.
func destinationManifests(ctx context.Context, destRef types.ImageReference, destCtx *types.SystemContext, want digest.Digest, co *copy.Options, checkBlobs bool) ([]digest.Digest, error) {
	src, err := destRef.NewImageSource(ctx, destCtx)
	if err != nil {
		return nil, fmt.Errorf("open destination image: %w", err)
	}
	defer src.Close()

	blob, mimeType, err := src.GetManifest(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read destination manifest: %w", err)
	}
	got, err := manifest.Digest(blob)
	if err != nil {
		return nil, fmt.Errorf("compute destination digest: %w", err)
	}
	if got != want {
		return nil, fmt.Errorf("destination holds %s instead of %s", got, want)
	}
	if !manifest.MIMETypeIsMultiImage(mimeType) {
		if checkBlobs {
			err = blobsPresent(ctx, src, blob, mimeType)
		}
		return []digest.Digest{want}, err
	}

	instances, err := selectedInstances(blob, mimeType, co)
	if err != nil {
		return nil, err
	}
	for _, d := range instances {
		if err := instancePresent(ctx, src, d, checkBlobs); err != nil {
			return nil, err
		}
	}
	return append([]digest.Digest{want}, instances...), nil
}

func instancePresent(ctx context.Context, src types.ImageSource, d digest.Digest, checkBlobs bool) error {
	blob, mimeType, err := src.GetManifest(ctx, &d)
	if err != nil {
		return fmt.Errorf("list instance %s missing at destination: %w", d, err)
	}
	if !checkBlobs {
		return nil
	}
	return blobsPresent(ctx, src, blob, mimeType)
}

// blobsPresent checks that src can serve the config and every layer of an image manifest,
// with the size the manifest gives.
func blobsPresent(ctx context.Context, src types.ImageSource, blob []byte, mimeType string) error {
	m, err := manifest.FromBlob(blob, mimeType)
	if err != nil {
		return fmt.Errorf("parse manifest: %w", err)
	}
	blobs := []types.BlobInfo{m.ConfigInfo()}
	for _, l := range m.LayerInfos() {
		blobs = append(blobs, l.BlobInfo)
	}
	for _, info := range blobs {
		// Schema 1 has no config blob, and layers with URLs are served by third parties.
		if info.Digest == "" || len(info.URLs) > 0 {
			continue
		}
		rc, size, err := src.GetBlob(ctx, info, none.NoCache)
		if err != nil {
			return fmt.Errorf("blob %s missing: %w", info.Digest, err)
		}
		rc.Close()
		if size >= 0 && info.Size >= 0 && size != info.Size {
			return fmt.Errorf("blob %s has %d bytes instead of %d", info.Digest, size, info.Size)
		}
	}
	return nil
}

// signaturesMirrored returns an error unless the destination has every sigstore signature
// attached to digests at the source. Copies push signatures after the manifest, so an interrupted run or
// one with --remove-signatures leaves an image without them.
//
// Only sigstore attachments are compared, because they are the signatures stored in the
// destination registry itself.
func signaturesMirrored(ctx context.Context, srcRef, destRef types.ImageReference, destCtx *types.SystemContext, co *copy.Options, digests []digest.Digest) error {
	if err := tagsServedLikeDigests(srcRef, co.SourceCtx); err != nil {
		return err
	}
	// Each lookup costs round trips to the source registry, so don't add them up.
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(max(1, int(co.MaxParallelDownloads))) //nolint:gosec // a small number, see --parallel-layers
	for _, d := range digests {
		group.Go(func() error {
			want, err := sigstoreSignatures(ctx, srcRef, co.SourceCtx, d)
			if err != nil || len(want) == 0 {
				return err
			}
			have, err := sigstoreSignatures(ctx, destRef, destCtx, d)
			if err != nil {
				return err
			}
			for _, sig := range want {
				if !slices.Contains(have, sig) {
					return fmt.Errorf("signature %s of %s missing at destination", sig, d)
				}
			}
			return nil
		})
	}
	return group.Wait() //nolint:wrapcheck // the errors are ours
}

// tagsServedLikeDigests returns an error if registries.conf has mirrors for ref that serve
// only digests or only tags. Signatures are looked up by tag, so that lookup would go to
// another registry than the image, which may be unreachable or hold other signatures.
func tagsServedLikeDigests(ref types.ImageReference, sys *types.SystemContext) error {
	reg, err := sysregistriesv2.FindRegistry(sys, ref.DockerReference().Name())
	if err != nil {
		return fmt.Errorf("load registries configuration: %w", err)
	}
	if reg == nil {
		return nil
	}
	for _, m := range reg.Mirrors {
		if reg.MirrorByDigestOnly || (m.PullFromMirror != "" && m.PullFromMirror != sysregistriesv2.MirrorAll) {
			return fmt.Errorf("mirror %s of %s does not serve both tags and digests", m.Location, reg.Prefix)
		}
	}
	return nil
}

// sigstoreSignatures returns the digests of the signatures attached to d in ref's repository,
// using the sigstore tag convention (sha256-<hex>.sig). It returns none if there is no such tag.
func sigstoreSignatures(ctx context.Context, ref types.ImageReference, sys *types.SystemContext, d digest.Digest) ([]digest.Digest, error) {
	// signature.SigstoreAttachmentTag does the same, but that package imports this one.
	tagged, err := reference.WithTag(reference.TrimNamed(ref.DockerReference()), strings.Replace(d.String(), ":", "-", 1)+".sig")
	if err != nil {
		return nil, fmt.Errorf("signature tag of %s: %w", d, err)
	}
	sigRef, err := docker.NewReference(tagged)
	if err != nil {
		return nil, fmt.Errorf("signature reference %s: %w", tagged, err)
	}
	src, err := sigRef.NewImageSource(ctx, sys)
	if isManifestUnknown(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open signature %s: %w", tagged, err)
	}
	defer src.Close()
	blob, mimeType, err := src.GetManifest(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("read signature %s: %w", tagged, err)
	}
	if mimeType != imgspecv1.MediaTypeImageManifest {
		return nil, fmt.Errorf("signature %s has unexpected type %q", tagged, mimeType)
	}
	m, err := manifest.OCI1FromManifest(blob)
	if err != nil {
		return nil, fmt.Errorf("parse signature %s: %w", tagged, err)
	}
	sigs := make([]digest.Digest, 0, len(m.Layers))
	for _, l := range m.Layers {
		sigs = append(sigs, l.Digest)
	}
	return sigs, nil
}

// isManifestUnknown reports whether err says that a manifest does not exist, for the same
// registry answers as c/image's unexported isManifestUnknownError. Other 404 shapes count as
// failures, which only costs a copy.
func isManifestUnknown(err error) bool {
	var coder errcode.ErrorCoder
	if errors.As(err, &coder) && coder.ErrorCode() == errcodev2.ErrorCodeManifestUnknown {
		return true
	}
	// registry.redhat.io and Harbor
	var e errcode.Error
	return errors.As(err, &e) && e.Code == errcode.ErrorCodeUnknown && strings.Contains(strings.ToLower(e.Message), "not found")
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
