package archive

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	digest "github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/oc-mirror/v2/internal/pkg/api/v2alpha1"
	"github.com/openshift/oc-mirror/v2/internal/pkg/history"
	clog "github.com/openshift/oc-mirror/v2/internal/pkg/log"
	"github.com/openshift/oc-mirror/v2/internal/pkg/mirror"
)

type MirrorArchive struct {
	Archiver
	adder                  archiveAdder
	destination            string
	iscPath                string
	workingDir             string
	cacheDir               string
	history                history.History
	blobGatherer           BlobsGatherer
	maxSize                int64
	strictArchiving        bool
	ignoreReleaseSignature bool
	logger                 clog.PluggableLoggerInterface

	early earlyBlobs
}

// NewMirrorArchive creates a new MirrorArchive instance
func NewMirrorArchive(opts *mirror.CopyOptions, destination, iscPath, workingDir, cacheDir string, maxSize int64, logg clog.PluggableLoggerInterface) (*MirrorArchive, error) {
	// create the history interface
	history, err := history.NewHistory(workingDir, opts.Global.Since, logg, history.OSFileCreator{})
	if err != nil {
		return &MirrorArchive{}, err
	}

	bg := NewImageBlobGatherer(opts, logg)

	if maxSize == 0 {
		maxSize = defaultSegSize
	}
	maxSize *= segMultiplier

	ma := MirrorArchive{
		destination:            destination,
		history:                history,
		blobGatherer:           bg,
		workingDir:             workingDir,
		cacheDir:               cacheDir,
		iscPath:                iscPath,
		maxSize:                maxSize,
		strictArchiving:        opts.Global.StrictArchiving,
		ignoreReleaseSignature: opts.Global.IgnoreReleaseSignature,
		logger:                 logg,
	}
	return &ma, nil
}

// BuildArchive creates an archive that contains:
// * docker/v2/repositories : manifests for all mirrored images
// * docker/v2/blobs/sha256 : blobs that haven't been mirrored (diff)
// * working-dir
// * image set config
//
// onBlobsGathered, if non-nil, runs once the image blobs diff is gathered (the last step
// needing the local registry) and before working-dir - which includes the registry's
// still-open log file - is archived. This lets callers stop the registry at the right
// time, avoiding a race between the tar header size and the log file still growing.
func (o *MirrorArchive) BuildArchive(ctx context.Context, schema v2alpha1.CollectorSchema, onBlobsGathered func()) error {
	o.early.tasks.Wait()
	err := o.addAll(ctx, schema, onBlobsGathered)
	if o.adder != nil {
		// make sure that any tarWriters or files opened by the adder are closed
		if closeErr := o.adder.close(); err == nil && closeErr != nil {
			err = fmt.Errorf("unable to finish the mirror archive: %w", closeErr)
		}
	}
	if err != nil {
		return errors.Join(err, o.removeUnfinished())
	}
	if err := o.moveFinished(); err != nil {
		return err
	}
	// update history file with the added blobs
	if _, err := o.history.Append(o.early.added); err != nil {
		return fmt.Errorf("unable to update history metadata: %w", err)
	}
	return nil
}

// addAll adds everything to the archive that isn't in it yet.
func (o *MirrorArchive) addAll(ctx context.Context, schema v2alpha1.CollectorSchema, onBlobsGathered func()) error {
	if err := o.open(); err != nil {
		return err
	}
	if o.early.err != nil {
		return fmt.Errorf("unable to add image blobs to the archive : %w", o.early.err)
	}
	// 1 - Add files and directories under the cache's docker/v2/repositories to the archive
	repositoriesDir := filepath.Join(o.cacheDir, cacheRepositoriesDir)
	err := o.adder.addAllFolder(repositoriesDir, o.cacheDir)
	if err != nil {
		return fmt.Errorf("unable to add cache repositories to the archive : %w", err)
	}
	// 2 - Add blobs
	addedBlobs, err := o.addImagesDiff(ctx, schema, o.early.history)
	if err != nil {
		return fmt.Errorf("unable to add image blobs to the archive : %w", err)
	}
	o.early.added = addedBlobs.Union(o.early.added)

	// 3 - local registry no longer needed: let the caller stop it before working-dir is added
	if onBlobsGathered != nil {
		onBlobsGathered()
	}

	// 4- Add working-dir contents to archive
	err = o.adder.addAllFolder(o.workingDir, filepath.Dir(o.workingDir))
	if err != nil {
		return fmt.Errorf("unable to add working-dir to the archive : %w", err)
	}
	// 5 - Add imageSetConfig
	iscName := imageSetConfigPrefix + time.Now().UTC().Format(time.RFC3339)
	err = o.adder.addFile(o.iscPath, iscName)
	if err != nil {
		return fmt.Errorf("unable to add image set configuration to the archive : %w", err)
	}
	return nil
}

// open creates the archive and reads which blobs earlier archives have, unless that is done.
func (o *MirrorArchive) open() error {
	if o.early.opened {
		return nil
	}
	if err := o.createTarball(); err != nil {
		return fmt.Errorf("unable to create the mirror archive: %w", err)
	}
	blobsInHistory, err := o.history.Read()
	if err != nil && !errors.Is(err, &history.EmptyHistoryError{}) {
		return fmt.Errorf("unable to read history metadata from working-dir : %w", err)
	}
	// ignoring the error otherwise: continuing with an empty map in blobsInHistory
	o.early.history = blobsInHistory
	o.early.opened = true
	return nil
}

func (o *MirrorArchive) unfinishedDir() string {
	return filepath.Join(o.destination, unfinishedArchiveDir)
}

func (o *MirrorArchive) removeUnfinished() error {
	if err := os.RemoveAll(o.unfinishedDir()); err != nil {
		return fmt.Errorf("unable to remove the unfinished archive: %w", err)
	}
	return nil
}

// moveFinished moves the archive files to the destination.
func (o *MirrorArchive) moveFinished() error {
	files, err := os.ReadDir(o.unfinishedDir())
	if err != nil {
		return fmt.Errorf("unable to finish the mirror archive: %w", err)
	}
	for _, file := range files {
		if err := os.Rename(filepath.Join(o.unfinishedDir(), file.Name()), filepath.Join(o.destination, file.Name())); err != nil {
			return fmt.Errorf("unable to finish the mirror archive: %w", err)
		}
	}
	return o.removeUnfinished()
}

// createTarball creates a tarball, there are two possible implementations currently:
// strictAdder: any files that exceed the maxArchiveSize specified in the imageSetConfig will
// cause the BuildArchive method to stop and return in error.
//
// permissiveAdder:
// any files that exceed the maxArchiveSize specified in the imageSetConfig will
// be added to standalone archives, and flagged in a warning at the end of the execution
func (o *MirrorArchive) createTarball() error {
	var err error
	var adder archiveAdder

	// Files left by an interrupted run
	if err := o.removeUnfinished(); err != nil {
		return err
	}
	if o.strictArchiving {
		adder, err = newStrictAdder(o.maxSize, o.unfinishedDir(), o.logger)
	} else {
		adder, err = newPermissiveAdder(o.maxSize, o.unfinishedDir(), o.logger)
	}

	if err != nil {
		return err
	}

	o.adder = adder

	return nil
}

// gatherWorkers is how many images are looked up in the local registry at the same time.
const gatherWorkers = 16

type gatheredBlobs struct {
	blobs sets.Set[string]
	err   error
}

// gatherBlobs looks up the blobs of all images. The results are in the order of the images.
func (o *MirrorArchive) gatherBlobs(ctx context.Context, schema v2alpha1.CollectorSchema) []gatheredBlobs {
	results := make([]gatheredBlobs, len(schema.AllImages))
	var group errgroup.Group
	group.SetLimit(gatherWorkers)
	for i, img := range schema.AllImages {
		if blobs, ok := o.early.gathered[img.Destination]; ok {
			results[i].blobs = blobs
			continue
		}
		allowedPlatforms := platformNames(schema.PlatformFilters[img.Origin])
		group.Go(func() error {
			results[i].blobs, results[i].err = o.blobGatherer.GatherBlobs(ctx, img.Destination, allowedPlatforms)
			return nil
		})
	}
	_ = group.Wait() // errors are in results
	return results
}

func platformNames(platforms []v2alpha1.InstancePlatformFilter) []string {
	names := make([]string, len(platforms))
	for i, p := range platforms {
		names[i] = p.String()
	}
	return names
}

func (o *MirrorArchive) addImagesDiff(ctx context.Context, schema v2alpha1.CollectorSchema, historyBlobs sets.Set[string]) (sets.Set[string], error) {
	allAddedBlobs := sets.New[string]()
	gathered := o.gatherBlobs(ctx, schema)
	for i, img := range schema.AllImages {
		imgBlobs, err := gathered[i].blobs, gathered[i].err
		var sigErr *SignatureBlobGathererError
		if err != nil && !errors.As(err, &sigErr) {
			return nil, fmt.Errorf("unable to find blobs corresponding to %s: %w", img.Destination, err)
		}

		if err := handleSignatureErrors(img, err); err != nil {
			var archiveErr *ArchiveError
			if errors.As(err, &archiveErr) && archiveErr.ReleaseErr != nil {
				if o.ignoreReleaseSignature {
					o.logger.Warn("[archive] skipping missing cosign signature for release image %s (--ignore-release-signature is set): %v", img.Destination, archiveErr.ReleaseErr)
				} else {
					return nil, archiveErr
				}
			}
		}

		addedBlobs, err := o.addBlobsDiff(imgBlobs, historyBlobs, allAddedBlobs)
		if err != nil {
			return nil, fmt.Errorf("unable to add blobs corresponding to %s: %w", img.Destination, err)
		}

		allAddedBlobs.Insert(addedBlobs.UnsortedList()...)
	}

	return allAddedBlobs, nil
}

func (o *MirrorArchive) addBlobsDiff(collectedBlobs, historyBlobs, alreadyAddedBlobs sets.Set[string]) (sets.Set[string], error) {
	blobsInDiff := sets.New[string]()
	for hash := range collectedBlobs {
		if historyBlobs.Has(hash) || alreadyAddedBlobs.Has(hash) || o.early.added.Has(hash) {
			continue
		}
		// Add to tar
		d, err := digest.Parse(hash)
		if err != nil {
			return nil, fmt.Errorf("error parsing digest %w", err)
		}
		blobPath := filepath.Join(o.cacheDir, cacheBlobsDir, d.Algorithm().String(), d.Encoded()[:2], d.Encoded())
		err = o.adder.addAllFolder(blobPath, o.cacheDir)
		if err != nil {
			return nil, err
		}
		blobsInDiff.Insert(hash)
	}
	return blobsInDiff, nil
}

func RemovePastArchives(destination string) error {
	if _, err := os.Stat(destination); err != nil {
		// Destination directory doesn't exist: no-op
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("failed to get past archives: %w", err)
	}
	const globPat string = "mirror_*.tar"
	files, err := filepath.Glob(filepath.Join(destination, globPat))
	if err != nil {
		return fmt.Errorf("error getting glob %q matches: %w", globPat, err)
	}
	for _, file := range files {
		if err := os.Remove(file); err != nil {
			return fmt.Errorf("error removing tar file: %w", err)
		}
	}
	return nil
}

func handleSignatureErrors(img v2alpha1.CopyImageSchema, err error) error {
	var sigErr *SignatureBlobGathererError
	if err == nil || !errors.As(err, &sigErr) {
		return nil
	}

	switch {
	case img.Type.IsOperator() && img.RebuiltTag == "":
		return &ArchiveError{OperatorErr: sigErr.SigError}
	case img.Type.IsRelease() && img.Type != v2alpha1.TypeCincinnatiGraph:
		return &ArchiveError{ReleaseErr: sigErr.SigError}
	case img.Type.IsAdditionalImage():
		return &ArchiveError{AdditionalImgErr: sigErr.SigError}
	case img.Type.IsHelmImage():
		return &ArchiveError{HelmErr: sigErr.SigError}
	}

	return nil
}
