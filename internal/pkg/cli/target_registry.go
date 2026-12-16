package cli

import (
	"fmt"
	"strings"

	"go.podman.io/image/v5/docker/reference"

	"github.com/openshift/oc-mirror/v2/internal/pkg/api/v2alpha1"
	"github.com/openshift/oc-mirror/v2/internal/pkg/consts"
	"github.com/openshift/oc-mirror/v2/internal/pkg/emoji"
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

// retargetImages rewrites the destinations of images mirrored to the local cache to the
// destinations disk to mirror gives them when pushing to target. Both keep the source
// path under the registry (or under target's path), so only the prefix changes.
// Images that were not mirrored to the cache are left out and returned in skipped.
// The rebuilt catalog's own cache entry (source and destination both in the cache) is
// left out too: disk to mirror pushes the rebuilt catalog under the catalog's own
// destination, so that entry already stands for it.
func retargetImages(images []v2alpha1.CopyImageSchema, localStorageFQDN, target string, maxNestedPaths int) (out []v2alpha1.CopyImageSchema, skipped []string, err error) {
	cachePrefix := consts.DockerProtocol + localStorageFQDN + "/"
	targetPrefix := consts.DockerProtocol + strings.Trim(strings.TrimPrefix(target, consts.DockerProtocol), "/") + "/"
	out = make([]v2alpha1.CopyImageSchema, 0, len(images))
	for _, img := range images {
		if img.Type == v2alpha1.TypeOperatorCatalog && img.Source == img.Destination {
			continue
		}
		if !strings.HasPrefix(img.Destination, cachePrefix) {
			skipped = append(skipped, img.Destination)
			continue
		}
		img.Destination = targetPrefix + strings.TrimPrefix(img.Destination, cachePrefix)
		out = append(out, img)
	}
	if maxNestedPaths > 0 {
		out, err = withMaxNestedPaths(out, maxNestedPaths)
	}
	return out, skipped, err
}

// generateClusterResourcesForTarget writes, during mirror to disk, the IDMS, ITMS,
// CatalogSource and ClusterCatalog files that disk to mirror would write for
// --target-registry, so they can be reviewed and committed before the push.
func (o *ExecutorSchema) generateClusterResourcesForTarget(images []v2alpha1.CopyImageSchema) error {
	if o.ClusterResources == nil {
		return fmt.Errorf("cluster resources generator is not initialized")
	}
	retargeted, skipped, err := retargetImages(images, o.Opts.LocalStorageFQDN, o.Opts.Global.TargetRegistry, o.Opts.Global.MaxNestedPaths)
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
