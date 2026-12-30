package archive

import (
	"context"
	"errors"
	"sync"

	"k8s.io/apimachinery/pkg/util/sets"

	"github.com/openshift/oc-mirror/v2/internal/pkg/api/v2alpha1"
)

// earlyBlobs is the state of blobs added to the archive while images are still being copied.
//
// Building the archive takes about as long as reading and writing all blobs. Doing it during
// the copies, which mostly wait for the network, hides that time, and the blobs just written
// to the cache don't have to be read from the disk again.
type earlyBlobs struct {
	tasks sync.WaitGroup
	slots chan struct{}

	mu       sync.Mutex // protects the fields below and the adder while tasks run
	opened   bool       // the archive was created and history is set
	history  sets.Set[string]
	added    sets.Set[string]
	gathered map[string]sets.Set[string] // by destination of the image
	stopped  bool
	err      error
}

// AddImage implements Archiver.
func (o *MirrorArchive) AddImage(ctx context.Context, img v2alpha1.CopyImageSchema, platforms []v2alpha1.InstancePlatformFilter) {
	e := &o.early
	if e.slots == nil {
		e.slots = make(chan struct{}, gatherWorkers)
		e.added = sets.New[string]()
		e.gathered = map[string]sets.Set[string]{}
	}
	e.tasks.Go(func() {
		e.slots <- struct{}{}
		defer func() { <-e.slots }()
		if e.isStopped() {
			return
		}
		blobs, err := o.blobGatherer.GatherBlobs(ctx, img.Destination, platformNames(platforms))
		// BuildArchive looks images with errors up again, and knows which errors matter.
		// Blobs are still complete if only signatures are missing.
		if sigErr := (*SignatureBlobGathererError)(nil); err != nil && !errors.As(err, &sigErr) {
			return
		}
		o.addEarly(blobs)
		if err == nil {
			o.early.remember(img.Destination, blobs)
		}
	})
}

func (e *earlyBlobs) isStopped() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stopped || e.err != nil
}

func (e *earlyBlobs) remember(destination string, blobs sets.Set[string]) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.gathered[destination] = blobs
}

func (o *MirrorArchive) addEarly(blobs sets.Set[string]) {
	e := &o.early
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.stopped || e.err != nil {
		return
	}
	if e.err = o.open(); e.err != nil {
		return
	}
	var added sets.Set[string]
	if added, e.err = o.addBlobsDiff(blobs, e.history, nil); e.err != nil {
		return
	}
	e.added.Insert(added.UnsortedList()...)
}

// Discard implements Archiver.
func (o *MirrorArchive) Discard() error {
	o.early.mu.Lock()
	o.early.stopped = true
	o.early.mu.Unlock()
	o.early.tasks.Wait()
	if o.adder != nil {
		o.adder.close()
	}
	return o.removeUnfinished()
}
