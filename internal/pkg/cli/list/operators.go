package list

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/blang/semver/v4"
	"github.com/operator-framework/operator-registry/alpha/declcfg"
	"github.com/operator-framework/operator-registry/alpha/model"
	"github.com/operator-framework/operator-registry/alpha/property"
	"github.com/spf13/cobra"
	"go.podman.io/image/v5/docker"
	"go.podman.io/image/v5/docker/reference"
	"k8s.io/kubectl/pkg/util/templates"

	"github.com/openshift/oc-mirror/v2/internal/pkg/consts"
	"github.com/openshift/oc-mirror/v2/internal/pkg/image"
	"github.com/openshift/oc-mirror/v2/internal/pkg/log"
	"github.com/openshift/oc-mirror/v2/internal/pkg/manifest"
	"github.com/openshift/oc-mirror/v2/internal/pkg/mirror"
	"github.com/openshift/oc-mirror/v2/internal/pkg/operator"
)

const (
	// Known catalog registries
	redhatCatalogRegistry      string = "registry.redhat.io/redhat/redhat-operator-index"
	communityCatalogRegistry   string = "registry.redhat.io/redhat/community-operator-index"
	certifiedCatalogRegistry   string = "registry.redhat.io/redhat/certified-operator-index"
	marketplaceCatalogRegistry string = "registry.redhat.io/redhat/redhat-marketplace-index"
)

// See https://redhat.atlassian.net/browse/OPRUN-4417
var marketplaceRemoveVersion semver.Version = semver.MustParse("4.22.0")

type listOperatorsOptions struct {
	catalogs   bool
	catalog    string
	operator   string
	channel    string
	version    string
	globalOpts *mirror.CopyOptions
}

func NewListOperatorsCommand(log log.PluggableLoggerInterface, globalOpts *mirror.CopyOptions) *cobra.Command {
	opts := &listOperatorsOptions{globalOpts: globalOpts}

	cmd := &cobra.Command{
		Use:   "operators",
		Short: "List available operator catalog content and versions",
		Example: templates.Examples(`
            # Output default operator catalogs for OpenShift release 4.8
            oc-mirror --v2 list operators --catalogs --version=4.8

            # List all operator packages in a catalog
            oc-mirror --v2 list operators --catalog=catalog-name

            # List all channels in an operator package
            oc-mirror --v2 list operators --catalog=catalog-name --package=package-name

            # List all available versions for a specified operator in a channel
            oc-mirror --v2 list operators --catalog=catalog-name --package=operator-name --channel=channel-name
    `),
		PreRunE: func(cmd *cobra.Command, args []string) error {
			if len(opts.version) > 0 {
				opts.catalogs = true
			}
			if len(opts.catalog) > 0 {
				if _, err := reference.ParseNamed(opts.catalog); err != nil {
					return fmt.Errorf("%q: %w", opts.catalog, err)
				}
			}
			if len(opts.operator) > 0 && len(opts.catalog) == 0 {
				return errors.New("must specify --catalog with --package")
			}
			if len(opts.channel) > 0 && len(opts.operator) == 0 {
				return errors.New("must specify --catalog and --package with --channel")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			// NOTE: we don't want help output on errors from here onwards
			cmd.SilenceUsage = true
			return run(cmd.Context(), log, opts)
		},
	}

	fs := cmd.Flags()
	fs.BoolVar(&opts.catalogs, "catalogs", false, "List available catalogs for an OpenShift release version. Requires --version.")
	fs.StringVar(&opts.version, "version", "", "Specify an OpenShift release version.")
	fs.StringVar(&opts.catalog, "catalog", "", "List information for a specified catalog.")
	fs.StringVar(&opts.operator, "package", "", "List information for a specified package. Requires --catalog.")
	fs.StringVar(&opts.channel, "channel", "", "List information for a specified channel. Requires --catalog and --package.")

	cmd.MarkFlagsRequiredTogether("catalogs", "version")
	cmd.MarkFlagsMutuallyExclusive("catalog", "catalogs")
	cmd.MarkFlagsOneRequired("catalog", "catalogs")

	return cmd
}

func run(ctx context.Context, log log.PluggableLoggerInterface, opts *listOperatorsOptions) error {
	var catalog model.Model
	var summaries []packageSummary
	if !opts.catalogs {
		var err error
		if len(opts.operator) > 0 {
			// Only the requested package is needed: skip decoding the rest of the catalog.
			catalog, err = downloadCatalog(ctx, log, opts.catalog, *opts.globalOpts, opts.operator)
		} else {
			summaries, err = loadPackageSummaries(ctx, log, opts.catalog, *opts.globalOpts)
		}
		if err != nil {
			return fmt.Errorf("failed to load catalog: %w", err)
		}
		log.Debug("Loaded catalog %s", opts.catalog)
	}

	var err error
	tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	switch {
	case len(opts.channel) > 0:
		pkg, ok := catalog[opts.operator]
		if !ok {
			return fmt.Errorf("operator %q not found in catalog", opts.operator)
		}
		ch, ok := pkg.Channels[opts.channel]
		if !ok {
			return fmt.Errorf("channel %q not found for operator %q", opts.channel, opts.operator)
		}
		err = listBundles(tw, ch)
	case len(opts.operator) > 0:
		pkg, ok := catalog[opts.operator]
		if !ok {
			return fmt.Errorf("operator %q not found in catalog", opts.operator)
		}
		err = listChannels(tw, pkg)
	case len(opts.catalog) > 0:
		printPackageSummaries(tw, summaries)
	case len(opts.version) > 0:
		err = listCatalogsForVersion(ctx, log, tw, opts.version, *opts.globalOpts)
	}
	tw.Flush()

	return err
}

func downloadCatalog(ctx context.Context, log log.PluggableLoggerInterface, catalog string, opts mirror.CopyOptions, packages ...string) (model.Model, error) {
	var m model.Model
	err := withCatalogConfigs(ctx, log, catalog, opts, func(handler operator.CatalogHandler, dcPath, _ string) error {
		var dc *declcfg.DeclarativeConfig
		var err error
		if len(packages) > 0 {
			dc, err = operator.LoadPackagesFS(ctx, os.DirFS(dcPath), packages)
		} else {
			dc, err = handler.GetDeclarativeConfig(ctx, dcPath)
		}
		if err != nil {
			return err
		}
		m, err = declcfg.ConvertToModel(*dc)
		if err != nil {
			return fmt.Errorf("failed to load catalog model: %w", err)
		}
		return nil
	})
	return m, err
}

// withCatalogConfigs makes the catalog's file-based configs available on disk and
// calls fn with their path and the cache entry dir ("" when not cached).
func withCatalogConfigs(ctx context.Context, log log.PluggableLoggerInterface, catalog string, opts mirror.CopyOptions, fn func(handler operator.CatalogHandler, dcPath, entryDir string) error) error {
	handler := operator.CatalogHandler{
		Log:      log,
		Mirror:   mirror.New(mirror.NewMirrorCopy(), nil),
		Manifest: manifest.New(log),
	}

	// CLID-27 ensure we pick up oci:// (on disk) catalogs
	imgSpec, err := image.ParseRef(catalog)
	if err != nil {
		return err
	}

	dcPath, entryDir, cleanup, err := extractCatalog(ctx, log, handler, imgSpec, catalog, opts)
	if err != nil {
		return err
	}
	defer cleanup()
	log.Debug("catalog extracted to %s", dcPath)
	return fn(handler, dcPath, entryDir)
}

// packageSummary is one row of `list operators --catalog`.
type packageSummary struct {
	Name           string `json:"name"`
	DisplayName    string `json:"displayName"`
	DefaultChannel string `json:"defaultChannel"`
}

// packageSummariesFile caches the package list of a catalog cache entry, so
// listing a cached catalog's packages needs no catalog decoding at all.
const packageSummariesFile = ".packages.json"

func loadPackageSummaries(ctx context.Context, log log.PluggableLoggerInterface, catalog string, opts mirror.CopyOptions) ([]packageSummary, error) {
	var summaries []packageSummary
	err := withCatalogConfigs(ctx, log, catalog, opts, func(handler operator.CatalogHandler, dcPath, entryDir string) error {
		if entryDir != "" {
			if data, err := os.ReadFile(filepath.Join(entryDir, packageSummariesFile)); err == nil {
				if err := json.Unmarshal(data, &summaries); err == nil {
					log.Debug("using cached package list")
					return nil
				}
			}
		}
		dc, err := handler.GetDeclarativeConfig(ctx, dcPath)
		if err != nil {
			return err
		}
		m, err := declcfg.ConvertToModel(*dc)
		if err != nil {
			return fmt.Errorf("failed to load catalog model: %w", err)
		}
		summaries = summarizePackages(m)
		if entryDir != "" {
			if data, err := json.Marshal(summaries); err == nil {
				// Best effort: a failed write only means the next listing decodes again.
				tmp := filepath.Join(entryDir, packageSummariesFile+".tmp")
				if os.WriteFile(tmp, data, 0o644) == nil {
					_ = os.Rename(tmp, filepath.Join(entryDir, packageSummariesFile))
				}
			}
		}
		return nil
	})
	return summaries, err
}

func summarizePackages(catalogModel model.Model) []packageSummary {
	summaries := make([]packageSummary, 0, len(catalogModel))
	for _, name := range slices.Sorted(maps.Keys(catalogModel)) {
		op := catalogModel[name]
		defChannelName := ""
		if op.DefaultChannel != nil {
			defChannelName = op.DefaultChannel.Name
		}
		summaries = append(summaries, packageSummary{Name: op.Name, DisplayName: getDisplayName(op), DefaultChannel: defChannelName})
	}
	return summaries
}

func printPackageSummaries(w io.Writer, summaries []packageSummary) {
	fmt.Fprintln(w, "NAME\tDISPLAY NAME\tDEFAULT CHANNEL")
	for _, s := range summaries {
		fmt.Fprintf(w, "%s\t%s\t%s\n", s.Name, s.DisplayName, s.DefaultChannel)
	}
}

// extractCatalog returns the directory holding the catalog's file-based configs, its cache
// entry directory ("" when not cached) and a function that removes temporary files.
//
// Registry catalogs are cached under <cache-dir>/.oc-mirror/catalogs/<name>/<digest>,
// so later searches of the same catalog digest only resolve the tag and skip both
// the download and the extraction. The cache is an optimisation: when it can't be used, the
// catalog is extracted to a temporary directory, as on-disk (oci://) catalogs always are.
func extractCatalog(ctx context.Context, log log.PluggableLoggerInterface, handler operator.CatalogHandler, imgSpec image.ImageSpec, catalog string, opts mirror.CopyOptions) (string, string, func(), error) {
	if imgSpec.Transport != consts.OciProtocol {
		cacheDir, err := catalogCacheDir(ctx, handler, imgSpec, opts)
		if err == nil {
			if dcPath, ok := cachedCatalogConfigs(cacheDir); ok {
				log.Debug("using cached catalog %s", cacheDir)
				return dcPath, cacheDir, func() {}, nil
			}
			var tmp string
			if tmp, err = newCatalogCacheEntry(cacheDir); err == nil {
				return extractCatalogToCache(ctx, log, handler, imgSpec, catalog, tmp, cacheDir, opts)
			}
		}
		log.Debug("catalog cache unavailable, extracting to a temporary directory: %v", err)
	}

	indexDir, err := os.MkdirTemp("", "oc-mirror-list-")
	if err != nil {
		return "", "", nil, fmt.Errorf("failed to create catalog extraction dir: %w", err)
	}
	cleanup := func() { os.RemoveAll(indexDir) }
	dcPath, err := extractCatalogTo(ctx, handler, imgSpec, catalog, indexDir, opts)
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	return dcPath, "", cleanup, nil
}

// newCatalogCacheEntry creates the temporary directory in which the entry cacheDir is built.
func newCatalogCacheEntry(cacheDir string) (string, error) {
	parent := filepath.Dir(cacheDir)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", fmt.Errorf("failed to create catalog cache dir: %w", err)
	}
	tmp, err := os.MkdirTemp(parent, ".tmp-")
	if err != nil {
		return "", fmt.Errorf("failed to create catalog extraction dir: %w", err)
	}
	return tmp, nil
}

// extractCatalogToCache extracts the catalog to tmp and turns it into the entry cacheDir.
//
// An entry counts only once its marker file exists, and is renamed into place, so an
// interrupted or concurrent run never leaves a partial entry behind. If that fails, this run
// still uses tmp.
func extractCatalogToCache(ctx context.Context, log log.PluggableLoggerInterface, handler operator.CatalogHandler, imgSpec image.ImageSpec, catalog, tmp, cacheDir string, opts mirror.CopyOptions) (string, string, func(), error) {
	cleanup := func() { os.RemoveAll(tmp) }
	dcPath, err := extractCatalogTo(ctx, handler, imgSpec, catalog, tmp, opts)
	if err != nil {
		cleanup()
		return "", "", nil, err
	}
	// Only the configs are needed once extracted: drop the image copy to save space.
	os.RemoveAll(filepath.Join(tmp, catalogImageDir))
	if err := commitCatalogCacheEntry(tmp, dcPath, cacheDir); err != nil {
		log.Debug("catalog not cached: %v", err)
		return dcPath, "", cleanup, nil
	}
	cached, ok := cachedCatalogConfigs(cacheDir)
	if !ok {
		return "", "", nil, fmt.Errorf("catalog cache entry %s is not readable", cacheDir)
	}
	return cached, cacheDir, func() {}, nil
}

func commitCatalogCacheEntry(tmp, dcPath, cacheDir string) error {
	rel, err := filepath.Rel(tmp, dcPath)
	if err != nil {
		return fmt.Errorf("locate catalog configs: %w", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, catalogCacheMarker), []byte(rel), 0o600); err != nil {
		return fmt.Errorf("write catalog cache marker: %w", err)
	}
	// Drop an incomplete entry, but not one that another run completed meanwhile.
	if _, ok := cachedCatalogConfigs(cacheDir); !ok {
		os.RemoveAll(cacheDir)
	}
	if err := os.Rename(tmp, cacheDir); err != nil {
		return fmt.Errorf("store catalog cache entry: %w", err)
	}
	return nil
}

func extractCatalogTo(ctx context.Context, handler operator.CatalogHandler, imgSpec image.ImageSpec, catalog, indexDir string, opts mirror.CopyOptions) (string, error) {
	if err := handler.EnsureCatalogInOCIFormat(ctx, imgSpec, catalog, indexDir, opts); err != nil {
		return "", err
	}
	return handler.ExtractOCIConfigLayers(imgSpec, indexDir)
}

// catalogCacheMarker is written last into a catalog cache entry. It holds the
// configs path relative to the entry.
const catalogCacheMarker = ".complete"

// catalogImageDir is where CatalogHandler copies the catalog image inside an index dir.
const catalogImageDir = "catalog-image"

func cachedCatalogConfigs(cacheDir string) (string, bool) {
	rel, err := os.ReadFile(filepath.Join(cacheDir, catalogCacheMarker))
	if err != nil || len(rel) == 0 {
		return "", false
	}
	dcPath := filepath.Join(cacheDir, string(rel))
	if info, err := os.Stat(dcPath); err != nil || !info.IsDir() {
		return "", false
	}
	return dcPath, true
}

// catalogCacheDir resolves the catalog's manifest digest (a single manifest
// request) and returns its cache entry directory.
func catalogCacheDir(ctx context.Context, handler operator.CatalogHandler, imgSpec image.ImageSpec, opts mirror.CopyOptions) (string, error) {
	base, err := cacheBaseDir(opts)
	if err != nil {
		return "", err
	}
	digest := imgSpec.Digest
	if !imgSpec.IsImageByDigestOnly() {
		sysCtx, err := opts.SrcImage.NewSystemContext()
		if err != nil {
			return "", err
		}
		digest, err = handler.Manifest.ImageDigest(ctx, sysCtx, imgSpec.ReferenceWithTransport)
		if err != nil {
			return "", err
		}
	}
	if digest == "" {
		return "", errors.New("catalog digest is empty")
	}
	return filepath.Join(base, ".oc-mirror", "catalogs", imgSpec.ComponentName(), digest), nil
}

// cacheBaseDir follows the executor's rules: --cache-dir, then OC_MIRROR_CACHE, then $HOME.
func cacheBaseDir(opts mirror.CopyOptions) (string, error) {
	if opts.Global != nil && opts.Global.CacheDir != "" {
		return opts.Global.CacheDir, nil
	}
	if dir := os.Getenv("OC_MIRROR_CACHE"); dir != "" {
		return dir, nil
	}
	return os.UserHomeDir()
}

func listBundles(w io.Writer, channel *model.Channel) error {
	fmt.Fprintln(w, "VERSIONS")
	for _, name := range slices.Sorted(maps.Keys(channel.Bundles)) {
		fmt.Fprintf(w, "%s\n", channel.Bundles[name].Version)
	}

	return nil
}

func listChannels(w io.Writer, pkg *model.Package) error {
	if pkg.DefaultChannel != nil {
		fmt.Fprintln(w, "NAME\tDISPLAY NAME\tDEFAULT CHANNEL")
		fmt.Fprintf(w, "%s\t%s\t%s\n", pkg.Name, getDisplayName(pkg), pkg.DefaultChannel.Name)
		fmt.Fprintln(w, "")
	}

	fmt.Fprintln(w, "PACKAGE\tCHANNEL\tHEAD")
	for _, name := range slices.Sorted(maps.Keys(pkg.Channels)) {
		ch := pkg.Channels[name]
		var head string
		if h, err := ch.Head(); err != nil {
			head = fmt.Sprintf("ERROR: %s", err)
		} else {
			head = h.Name
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n", pkg.Name, ch.Name, head)
	}

	return nil
}

func listOperators(w io.Writer, catalogModel model.Model) error {
	printPackageSummaries(w, summarizePackages(catalogModel))
	return nil
}

func getDisplayName(pkg *model.Package) string {
	// In the OLMv0 data model, the display name is not a property of the
	// operator/package but is instead buried within a CSV bundle metadata.
	// The OLM teams' advice to recover that info is to use the value from the
	// highest version bundle in the package.
	var highest *model.Bundle
	for _, ch := range pkg.Channels {
		for _, bundle := range ch.Bundles {
			if highest == nil || bundle.Version.GT(highest.Version) {
				highest = bundle
			}
		}
	}

	if highest == nil {
		return ""
	}

	// Try to get the display name from the "olm.csv.metadata" property from some operator's bundle.
	for _, prop := range highest.Properties {
		if prop.Type != property.TypeCSVMetadata {
			continue
		}
		var val property.CSVMetadata
		if err := json.Unmarshal(prop.Value, &val); err == nil {
			return val.DisplayName
		}
	}

	return ""
}

func listCatalogsForVersion(ctx context.Context, log log.PluggableLoggerInterface, w io.Writer, version string, opts mirror.CopyOptions) error {
	fmt.Fprintln(w, "Available OpenShift OperatorHub catalogs:")
	fmt.Fprintf(w, "OpenShift %s:\n", version)

	defaultCatalogs := []string{redhatCatalogRegistry, certifiedCatalogRegistry, communityCatalogRegistry}
	if sv, err := semver.ParseTolerant(version); err == nil && sv.LT(marketplaceRemoveVersion) {
		defaultCatalogs = append(defaultCatalogs, marketplaceCatalogRegistry)
	}

	var errs []error
	for _, catalog := range defaultCatalogs {
		ref := fmt.Sprintf("%s:v%s", catalog, version)
		log.Debug("Checking whether catalog %q exists", ref)
		exists, err := taggedCatalogExists(ctx, ref, opts)
		if err != nil {
			errs = append(errs, fmt.Errorf("failed to check catalog %q versions: %w", catalog, err))
			continue
		}
		if exists {
			fmt.Fprintf(w, "%s\n", ref)
		} else {
			fmt.Fprintf(w, "Invalid catalog reference %q, please check version\n", ref)
		}
	}

	return errors.Join(errs...)
}

func taggedCatalogExists(ctx context.Context, catalog string, opts mirror.CopyOptions) (bool, error) {
	ref, err := docker.ParseReference("//" + catalog)
	if err != nil {
		return false, fmt.Errorf("failed to parse catalog reference: %w", err)
	}

	// Use the source image options so that --authfile and other source registry
	// options are honored when checking catalog availability.
	sysCtx, err := opts.SrcImage.NewSystemContext()
	if err != nil {
		return false, fmt.Errorf("failed to create source system context: %w", err)
	}

	src, err := ref.NewImageSource(ctx, sysCtx)
	if err != nil {
		msg := strings.ToLower(err.Error())
		if strings.Contains(msg, "manifest unknown") || strings.Contains(msg, "not found") {
			return false, nil
		}
		return false, fmt.Errorf("failed to load catalog image: %w", err)
	}
	defer src.Close()
	// If the tagged image has a valid manifest, then we know the tag is valid
	// without having to go through its tag list (which might be huge)
	return true, nil
}
