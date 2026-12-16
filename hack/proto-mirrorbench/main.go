// proto-mirrorbench serves a source registry with added latency, seeded with
// multi-arch images, and writes an ImageSetConfiguration that mirrors them by digest.
// It is a benchmark helper for the skip-existing prototype, not for upstream.
package main

import (
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:5002", "source registry address")
	n := flag.Int("images", 40, "number of images")
	latency := flag.Duration("latency", 40*time.Millisecond, "added latency per request (after seeding)")
	out := flag.String("isc", "isc.yaml", "ImageSetConfiguration to write")
	flag.Parse()

	reg := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
	var delay time.Duration
	go func() {
		log.Fatal(http.ListenAndServe(*addr, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			time.Sleep(delay)
			reg.ServeHTTP(w, r)
		})))
	}()
	time.Sleep(200 * time.Millisecond)

	f, err := os.Create(*out)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Fprintln(f, "kind: ImageSetConfiguration\napiVersion: mirror.openshift.io/v2alpha1\nmirror:\n  additionalImages:")
	for i := 0; i < *n; i++ {
		var adds []mutate.IndexAddendum
		for _, arch := range []string{"amd64", "arm64"} {
			img, err := random.Image(256*1024, 3)
			if err != nil {
				log.Fatal(err)
			}
			cf, _ := img.ConfigFile()
			cf.OS, cf.Architecture = "linux", arch
			img, _ = mutate.ConfigFile(img, cf)
			adds = append(adds, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}}})
		}
		idx := mutate.AppendManifests(mutate.IndexMediaType(empty.Index, types.OCIImageIndex), adds...)
		ref, _ := name.ParseReference(fmt.Sprintf("%s/bench/img%03d:v1", *addr, i), name.Insecure)
		if err := remote.WriteIndex(ref, idx); err != nil {
			log.Fatal(err)
		}
		d, _ := idx.Digest()
		fmt.Fprintf(f, "  - name: %s/bench/img%03d@%s\n", *addr, i, d)
	}
	f.Close()
	delay = *latency
	log.Printf("seeded %d images; serving with %s latency", *n, *latency)
	select {}
}
