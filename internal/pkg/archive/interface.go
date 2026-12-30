package archive

import (
	"context"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/oc-mirror/v2/internal/pkg/api/v2alpha1"
)

type BlobsGatherer interface {
	// GatherBlobs returns all blobs for the given image.
	// allowedPlatforms is the set of os/arch pairs that were intentionally mirrored
	// (from CollectorSchema.PlatformFilters). Missing platforms outside this set are
	// skipped; missing platforms inside it are real errors.
	GatherBlobs(ctx context.Context, imgRef string, allowedPlatforms []string) (sets.Set[string], error)
}

type Archiver interface {
	// AddImage starts adding the blobs of an image that is already in the cache to the
	// archive, and returns at once. It saves BuildArchive from doing it later, and may be
	// called for any part of the images that BuildArchive gets.
	AddImage(ctx context.Context, img v2alpha1.CopyImageSchema, platforms []v2alpha1.InstancePlatformFilter)
	// Discard removes the unfinished archive, if AddImage was called but BuildArchive won't be.
	Discard() error
	// BuildArchive creates the mirror archive. onBlobsGathered, if non-nil, is called
	// once the local registry is no longer needed, before working-dir is archived.
	BuildArchive(ctx context.Context, schema v2alpha1.CollectorSchema, onBlobsGathered func()) error
}

type UnArchiver interface {
	// Unarchive extracts the archive. Blobs may still be extracted in the background when it
	// returns: the local registry serves them from the archive until they are on the disk.
	Unarchive() error
	// Wait returns when everything is extracted. The local registry must be stopped before.
	Wait() error
}

type archiveAdder interface {
	addFile(pathToFile string, pathInTar string) error
	addAllFolder(folderToAdd string, relativeTo string) error
	close() error
}
