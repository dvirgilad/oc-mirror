package cli

import (
	"fmt"
	"strings"

	"go.podman.io/image/v5/docker/reference"

	"github.com/openshift/oc-mirror/v2/internal/pkg/api/v2alpha1"
	"github.com/openshift/oc-mirror/v2/internal/pkg/consts"
	"github.com/openshift/oc-mirror/v2/internal/pkg/emoji"
	"github.com/openshift/oc-mirror/v2/internal/pkg/mirror"
	"github.com/openshift/oc-mirror/v2/internal/pkg/operator"
	"github.com/openshift/oc-mirror/v2/internal/pkg/release"
)

// validateTargetRegistry checks --target-registry: it only applies to mirror to disk,
// and must name a registry the way the disk-to-mirror destination does.
func validateTargetRegistry(target, dest string) error {
	if target == "" {
		return nil
	}
	if !strings.HasPrefix(dest, consts.FileProtocol) {
		return fmt.Errorf("--target-registry only applies to mirror to disk (a file:// destination); disk to mirror and mirror to mirror write cluster resources for their own destination")
	}
	if !strings.HasPrefix(target, consts.DockerProtocol) {
		return fmt.Errorf("--target-registry must have the docker:// prefix, like the disk-to-mirror destination")
	}
	host := strings.TrimPrefix(target, consts.DockerProtocol)
	if strings.Trim(host, "/") == "" {
		return fmt.Errorf("--target-registry %q names no registry", target)
	}
	if _, err := reference.ParseNormalizedNamed(strings.TrimSuffix(host, "/") + "/x"); err != nil {
		return fmt.Errorf("--target-registry %q is not a valid registry: %w", target, err)
	}
	return nil
}

// validateTargetPlatform makes the checks on the platform's target repositories that disk to
// mirror makes for its destination, for --target-registry.
func (o *ExecutorSchema) validateTargetPlatform() error {
	if o.Opts.Global.TargetRegistry == "" {
		return nil
	}
	opts := *o.Opts
	opts.Mode = mirror.DiskToMirror
	opts.Destination = strings.TrimRight(o.Opts.Global.TargetRegistry, "/")
	if err := release.ValidatePlatformDestination(o.Config.Mirror.Platform, opts); err != nil {
		return fmt.Errorf("--target-registry: %w", err)
	}
	return nil
}

// retargetImages rewrites the destinations of images mirrored to the local cache to the
// destinations disk to mirror gives them when pushing to --target-registry. The cache keeps
// the source paths, so besides the registry only these change:
//   - releases and their components go to the platform's target repositories, if set
//   - a filtered catalog pinned by digest is tagged with the digest of the filtered image
//   - --max-nested-paths is applied
//
// Images that were not mirrored to the cache are left out and returned in skipped.
// The rebuilt catalog's own cache entry (source and destination both in the cache) is
// left out too: disk to mirror pushes the rebuilt catalog under the catalog's own
// destination, so that entry already stands for it.
func (o *ExecutorSchema) retargetImages(images []v2alpha1.CopyImageSchema) (out []v2alpha1.CopyImageSchema, skipped []string, err error) {
	cachePrefix := consts.DockerProtocol + o.Opts.LocalStorageFQDN + "/"
	targetPrefix := consts.DockerProtocol + strings.Trim(strings.TrimPrefix(o.Opts.Global.TargetRegistry, consts.DockerProtocol), "/") + "/"
	schema := v2alpha1.CollectorSchema{AllImages: make([]v2alpha1.CopyImageSchema, 0, len(images))}
	for _, img := range images {
		if img.Type == v2alpha1.TypeOperatorCatalog && img.Source == img.Destination {
			continue
		}
		cached, ok := strings.CutPrefix(img.Destination, cachePrefix)
		if !ok {
			skipped = append(skipped, img.Destination)
			continue
		}
		repo, tag, _ := strings.Cut(cached, ":")
		img.Destination = targetPrefix + release.DestinationRepository(o.Config.Mirror.Platform, img.Type, repo) + ":" + tag
		schema.AllImages = append(schema.AllImages, img)
	}
	operator.TagRebuiltCatalogByDigestOnly(&schema, o.Opts.LocalStorageFQDN, o.Opts.Global.WorkingDir)
	out = schema.AllImages
	if o.Opts.Global.MaxNestedPaths > 0 {
		if out, err = withMaxNestedPaths(out, o.Opts.Global.MaxNestedPaths); err != nil {
			return nil, nil, err
		}
	}
	if err := release.ValidatePlatformImageDestinations(o.Config.Mirror.Platform, out); err != nil {
		return nil, nil, fmt.Errorf("--target-registry: %w", err)
	}
	return out, skipped, nil
}

// generateClusterResourcesForTarget writes, during mirror to disk, the IDMS, ITMS,
// CatalogSource and ClusterCatalog files that disk to mirror would write for
// --target-registry, so they can be reviewed and committed before the push.
//
// It must run after the archive is built: the archive includes the working-dir, and disk to
// mirror would leave these files next to the ones it generates for its own destination.
func (o *ExecutorSchema) generateClusterResourcesForTarget(images []v2alpha1.CopyImageSchema) error {
	if o.Opts.Global.TargetRegistry == "" {
		return nil
	}
	if o.ClusterResources == nil {
		return fmt.Errorf("cluster resources generator is not initialized")
	}
	retargeted, skipped, err := o.retargetImages(images)
	if err != nil {
		return err
	}
	for _, s := range skipped {
		o.Log.Warn("%s is not in the local cache, so it is left out of the cluster resources for %s", s, o.Opts.Global.TargetRegistry)
	}
	o.Log.Info(emoji.PageFacingUp+" Generating cluster resources for %s...", o.Opts.Global.TargetRegistry)
	if err := o.generateImageMirrorSet(retargeted); err != nil {
		return err
	}
	return o.generateCatalogResources(retargeted)
}
