// proto-registry serves an in-memory registry on 127.0.0.1:5001 and pushes the
// given OCI layout catalogs to it as localhost:5001/catalog:<tag>. Benchmark helper only.
package main

import (
	"log"
	"net"
	"net/http"
	"os"
	"strings"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/layout"
	"github.com/google/go-containerregistry/pkg/v1/remote"
)

func main() {
	ln, err := net.Listen("tcp", "127.0.0.1:5001")
	if err != nil {
		log.Fatal(err)
	}
	go func() { log.Fatal(http.Serve(ln, registry.New(registry.Logger(log.New(os.Stderr, "", 0))))) }()
	for _, arg := range os.Args[1:] { // tag=path
		parts := strings.SplitN(arg, "=", 2)
		p, err := layout.FromPath(parts[1])
		if err != nil {
			log.Fatal(err)
		}
		idx, _ := p.ImageIndex()
		m, _ := idx.IndexManifest()
		img, err := idx.Image(m.Manifests[0].Digest)
		if err != nil {
			log.Fatal(err)
		}
		ref, _ := name.ParseReference("127.0.0.1:5001/catalog:"+parts[0], name.Insecure)
		if err := remote.Write(ref, img); err != nil {
			log.Fatal(err)
		}
		log.Printf("pushed %s", ref)
	}
	select {}
}
