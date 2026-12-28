package integration_test

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("mirrorToDisk with --target-registry", func() {
	var workDir string

	BeforeEach(func() { workDir = setupWorkDir() })
	AfterEach(func() { cleanupWorkDir(workDir) })

	createdAt := regexp.MustCompile(`(?m)^.*createdAt.*\n`)
	// clusterResources returns the generated files that both workflows write, by name.
	clusterResources := func() map[string]string {
		files := map[string]string{}
		for _, pattern := range []string{"idms-*.yaml", "itms-*.yaml", "cs-*.yaml", "cc-*.yaml"} {
			paths, err := filepath.Glob(filepath.Join(workDir, dirWorkingDir, dirClusterResources, pattern))
			Expect(err).NotTo(HaveOccurred())
			for _, path := range paths {
				data, err := os.ReadFile(path)
				Expect(err).NotTo(HaveOccurred())
				files[filepath.Base(path)] = createdAt.ReplaceAllString(string(data), "")
			}
		}
		return files
	}

	DescribeTable("writes the cluster resources that diskToMirror writes for that registry", func(mirrorConfig func() string) {
		isc := filepath.Join(workDir, "isc.yaml")
		Expect(os.WriteFile(isc, []byte("kind: ImageSetConfiguration\napiVersion: mirror.openshift.io/v2alpha1\nmirror:\n"+mirrorConfig()), 0o600)).To(Succeed())

		By("mirroring to disk for the registry")
		result, err := runner.MirrorToDisk(ctx, isc, workDir, "--target-registry", "docker://"+testRegistry.Endpoint())
		expectOcMirrorCommandSuccess(result, err)
		predicted := clusterResources()
		Expect(predicted).NotTo(BeEmpty())
		expectNoRepositoriesInRegistry(*testRegistry)

		By("checking the archive does not carry them")
		for _, archive := range findTarArchives(workDir) {
			for _, entry := range listTarEntries(archive) {
				Expect(entry).NotTo(MatchRegexp(dirClusterResources + `/.+`))
			}
		}

		By("pushing the archive to the registry")
		result, err = runner.DiskToMirror(ctx, isc, workDir, testRegistry.Endpoint(), "--dest-tls-verify=false")
		expectOcMirrorCommandSuccess(result, err)
		Expect(clusterResources()).To(Equal(predicted))
	},
		Entry("with a release and a filtered catalog by tag", func() string {
			return fmt.Sprintf("  platform:\n    release: %q\n  operators:\n  - catalog: %s\n    packages:\n    - name: foo\n", testReleaseImage, happyPathCatalog)
		}),
		Entry("with custom release repositories", func() string {
			return fmt.Sprintf("  platform:\n    targetImageRepo: custom/payload\n    targetComponentRepo: custom/components\n    release: %q\n", testReleaseImage)
		}),
		Entry("with a filtered catalog pinned by digest", func() string {
			return "  operators:\n  - catalog: " + fixtureByDigest(happyPathCatalog) + "\n    packages:\n    - name: foo\n"
		}),
	)
})
