package integration_test

import (
	"io/fs"
	"os"
	"path/filepath"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("skipping images the destination already holds", func() {
	var workDir string

	BeforeEach(func() { workDir = setupWorkDir() })
	AfterEach(func() { cleanupWorkDir(workDir) })

	// The bundle is pinned by digest, the only kind of source that can be skipped.
	additionalImageConfig := func() string {
		data := "kind: ImageSetConfiguration\napiVersion: mirror.openshift.io/v2alpha1\nmirror:\n" +
			"  additionalImages:\n  - name: " + fixtureByDigest(bundleImage("foo-bundle-v0.3.1")) + "\n    targetTag: bundle\n"
		isc := filepath.Join(workDir, "isc.yaml")
		Expect(os.WriteFile(isc, []byte(data), 0o600)).To(Succeed())
		return isc
	}

	It("still enforces the trust policy with --secure-policy", func() {
		isc := additionalImageConfig()
		By("mirroring the image without a policy")
		result, err := runner.MirrorToMirror(ctx, isc, workDir, testRegistry.Endpoint(), "--dest-tls-verify=false")
		expectOcMirrorCommandSuccess(result, err)

		By("mirroring it again with a policy that rejects it")
		result, err = runner.MirrorToMirror(ctx, isc, workDir, testRegistry.Endpoint(), "--dest-tls-verify=false",
			"--secure-policy=true", "--policy", filepath.Join(policiesDir, "reject-all.json"))
		expectOcMirrorExitCode(result, err, 8, "is rejected by policy")
	})

	It("adds the signatures that an earlier run left out", func() {
		isc := filepath.Join(iscDir, "signatures", "isc-signatures.yaml")
		By("mirroring without signatures")
		result, err := runner.MirrorToMirror(ctx, isc, workDir, testRegistry.Endpoint(), "--dest-tls-verify=false", "--remove-signatures=true")
		expectOcMirrorCommandSuccess(result, err)
		expectNoSignaturesInRegistry(*testRegistry)

		By("mirroring again with signatures")
		result, err = runner.MirrorToMirror(ctx, isc, workDir, testRegistry.Endpoint(), "--dest-tls-verify=false")
		expectOcMirrorCommandSuccess(result, err)
		expectSignaturesInRegistry(*testRegistry)
	})

	It("restores a blob that the local cache lost", func() {
		isc := additionalImageConfig()
		cache := filepath.Join(workDir, "cache")
		By("mirroring to disk")
		result, err := runner.MirrorToDisk(ctx, isc, workDir, "--cache-dir", cache)
		expectOcMirrorCommandSuccess(result, err)

		By("losing the largest blob of the cache")
		var lost string
		var size int64
		blobs := filepath.Join(cache, ".oc-mirror", ".cache", "docker", "registry", "v2", "blobs")
		Expect(filepath.Walk(blobs, func(path string, info fs.FileInfo, err error) error {
			if err == nil && !info.IsDir() && info.Size() > size {
				lost, size = path, info.Size()
			}
			return err
		})).To(Succeed())
		Expect(os.RemoveAll(filepath.Dir(lost))).To(Succeed())

		By("mirroring to disk again, archiving everything")
		result, err = runner.MirrorToDisk(ctx, isc, workDir, "--cache-dir", cache, "--since", "2020-01-01")
		expectOcMirrorCommandSuccess(result, err)
		Expect(lost).To(BeARegularFile())
	})
})
