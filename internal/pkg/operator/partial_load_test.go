package operator

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/operator-framework/operator-registry/alpha/declcfg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const fooFBC = `{"schema":"olm.package","name":"foo","defaultChannel":"stable"}
{"schema":"olm.channel","package":"foo","name":"stable","entries":[{"name":"foo.v1.0.0"},{"name":"foo.v1.1.0","replaces":"foo.v1.0.0"}]}
{"schema":"olm.bundle","package":"foo","name":"foo.v1.0.0","image":"example.com/foo-bundle:v1.0.0","properties":[{"type":"olm.package","value":{"packageName":"foo","version":"1.0.0"}}]}
{"schema":"olm.bundle","package":"foo","name":"foo.v1.1.0","image":"example.com/foo-bundle:v1.1.0","properties":[{"type":"olm.package","value":{"packageName":"foo","version":"1.1.0"}}]}
{"schema":"olm.deprecations","package":"foo","entries":[{"reference":{"schema":"olm.bundle","name":"foo.v1.0.0"},"message":"old"}]}
`

const barFBC = `---
schema: olm.package
name: bar
defaultChannel: alpha
---
schema: olm.channel
package: bar
name: alpha
entries:
  - name: bar.v0.1.0
---
schema: olm.bundle
package: bar
name: bar.v0.1.0
image: example.com/bar-bundle:v0.1.0
properties:
  - type: olm.package
    value:
      packageName: bar
      version: 0.1.0
`

// a package whose name contains "foo" must not leak into a "foo" load
const foobarFBC = `{"schema":"olm.package","name":"foobar","defaultChannel":"stable"}
{"schema":"olm.channel","package":"foobar","name":"stable","entries":[{"name":"foobar.v2.0.0"}]}
{"schema":"olm.bundle","package":"foobar","name":"foobar.v2.0.0","image":"example.com/foobar-bundle:v2.0.0","properties":[{"type":"olm.package","value":{"packageName":"foobar","version":"2.0.0"}}]}
`

func testCatalogFS() fstest.MapFS {
	return fstest.MapFS{
		"foo/catalog.json":    {Data: []byte(fooFBC)},
		"bar/catalog.yaml":    {Data: []byte(barFBC)},
		"foobar/catalog.json": {Data: []byte(foobarFBC)},
	}
}

func TestLoadPackagesFSMatchesFullLoad(t *testing.T) {
	ctx := context.Background()
	fsys := testCatalogFS()

	full, err := declcfg.LoadFS(ctx, fsys)
	require.NoError(t, err)

	for _, pkgs := range [][]string{{"foo"}, {"bar"}, {"foobar"}, {"foo", "bar"}} {
		t.Run(strings.Join(pkgs, ","), func(t *testing.T) {
			got, err := LoadPackagesFS(ctx, fsys, pkgs)
			require.NoError(t, err)
			assertSameContent(t, onlyPackages(full, pkgs), got)
		})
	}
}

func TestLoadPackagesFSSkipsUnrelatedFiles(t *testing.T) {
	fsys := testCatalogFS()
	// Not valid FBC: a full load fails, but it never mentions "bar", so it must not be decoded.
	fsys["broken/catalog.json"] = &fstest.MapFile{Data: []byte(`{"schema": "olm.package", "name": "zzz"`)}

	_, err := declcfg.LoadFS(context.Background(), fsys)
	require.Error(t, err)

	got, err := LoadPackagesFS(context.Background(), fsys, []string{"bar"})
	require.NoError(t, err)
	require.Len(t, got.Packages, 1)
	assert.Equal(t, "bar", got.Packages[0].Name)
}

func TestLoadPackagesFSHonorsIndexIgnore(t *testing.T) {
	fsys := testCatalogFS()
	fsys[".indexignore"] = &fstest.MapFile{Data: []byte("foo/\n")}

	got, err := LoadPackagesFS(context.Background(), fsys, []string{"foo"})
	require.NoError(t, err)
	assert.Empty(t, got.Packages)
	assert.Empty(t, got.Bundles)
}

func TestLoadPackagesFSUnknownPackage(t *testing.T) {
	got, err := LoadPackagesFS(context.Background(), testCatalogFS(), []string{"missing"})
	require.NoError(t, err)
	assert.Empty(t, got.Packages)
}

func TestLoadPackagesFSNoPackages(t *testing.T) {
	_, err := LoadPackagesFS(context.Background(), testCatalogFS(), nil)
	require.Error(t, err)
}

// TestLoadPackagesFSRealCatalog compares a partial load with a full load on a real
// catalog directory. Set OC_MIRROR_TEST_CATALOG_DIR to a configs directory to run it.
func TestLoadPackagesFSRealCatalog(t *testing.T) {
	dir := os.Getenv("OC_MIRROR_TEST_CATALOG_DIR")
	if dir == "" {
		t.Skip("OC_MIRROR_TEST_CATALOG_DIR not set")
	}
	ctx := context.Background()
	fsys := os.DirFS(dir)
	full, err := declcfg.LoadFS(ctx, fsys)
	require.NoError(t, err)
	for _, p := range full.Packages {
		got, err := LoadPackagesFS(ctx, fsys, []string{p.Name})
		require.NoError(t, err, p.Name)
		assertSameContent(t, onlyPackages(full, []string{p.Name}), got)
	}
}

func onlyPackages(dc *declcfg.DeclarativeConfig, pkgs []string) *declcfg.DeclarativeConfig {
	keep := func(name string) bool { return slices.Contains(pkgs, name) }
	out := &declcfg.DeclarativeConfig{}
	for _, p := range dc.Packages {
		if keep(p.Name) {
			out.Packages = append(out.Packages, p)
		}
	}
	for _, c := range dc.Channels {
		if keep(c.Package) {
			out.Channels = append(out.Channels, c)
		}
	}
	for _, b := range dc.Bundles {
		if keep(b.Package) {
			out.Bundles = append(out.Bundles, b)
		}
	}
	for _, d := range dc.Deprecations {
		if keep(d.Package) {
			out.Deprecations = append(out.Deprecations, d)
		}
	}
	for _, o := range dc.Others {
		if keep(o.Package) {
			out.Others = append(out.Others, o)
		}
	}
	return out
}

// assertSameContent compares two configs ignoring order, which depends on the
// concurrent walk.
func assertSameContent(t *testing.T, want, got *declcfg.DeclarativeConfig) {
	t.Helper()
	names := func(dc *declcfg.DeclarativeConfig) []string {
		var n []string
		for _, p := range dc.Packages {
			n = append(n, "pkg/"+p.Name+"/"+p.DefaultChannel)
		}
		for _, c := range dc.Channels {
			n = append(n, fmt.Sprint("ch/", c.Package, "/", c.Name, "/", c.Entries))
		}
		for _, b := range dc.Bundles {
			n = append(n, fmt.Sprint("b/", b.Package, "/", b.Name, "/", b.Image, "/", len(b.Properties), "/", len(b.RelatedImages)))
		}
		for _, d := range dc.Deprecations {
			n = append(n, fmt.Sprint("d/", d.Package, "/", d.Entries))
		}
		for _, o := range dc.Others {
			n = append(n, "o/"+o.Schema+"/"+o.Package+"/"+o.Name)
		}
		slices.Sort(n)
		return n
	}
	assert.Equal(t, names(want), names(got))
}
