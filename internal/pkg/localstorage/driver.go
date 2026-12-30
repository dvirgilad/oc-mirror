// Package localstorage is the storage of oc-mirror's embedded cache registry.
package localstorage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/distribution/distribution/v3/registry/storage/driver"
	"github.com/distribution/distribution/v3/registry/storage/driver/base"
	"github.com/distribution/distribution/v3/registry/storage/driver/factory"
	"github.com/distribution/distribution/v3/registry/storage/driver/filesystem"
	"github.com/google/uuid"
)

// DriverName is the name of the storage driver in the registry configuration. It takes the
// parameters of distribution's filesystem driver and uses the same layout on disk.
const DriverName = "ocmirror"

// uploadsDir holds unfinished uploads, which the registry never resumes after a restart.
const uploadsDir = "/_uploads/"

func init() {
	factory.Register(DriverName, driverFactory{})
}

type driverFactory struct{}

func (driverFactory) Create(ctx context.Context, parameters map[string]any) (driver.StorageDriver, error) { //nolint:ireturn // required by factory.StorageDriverFactory
	fsDriver, err := filesystem.FromParameters(parameters)
	if err != nil {
		return nil, fmt.Errorf("create filesystem storage driver: %w", err)
	}
	root, _ := parameters["rootdirectory"].(string)
	// Base checks paths and names the driver in errors, as for distribution's own drivers.
	return &base.Base{StorageDriver: &storageDriver{Driver: fsDriver, root: root, sync: defaultSyncer}}, nil
}

// storageDriver is distribution's filesystem driver, except that writes return before they
// are flushed to the disk.
//
// The filesystem driver makes several fsync calls per blob, most of them for the state of
// the upload, and every copy waits for them: on disks with slow flushes they take most of the
// time of a mirror run. Here only the files that are kept are flushed, in the background.
// Flush waits for them.
type storageDriver struct {
	*filesystem.Driver
	root string
	sync *syncer
}

func (d *storageDriver) Name() string { return DriverName }

func (d *storageDriver) fullPath(path string) string { return filepath.Join(d.root, path) }

// GetContent returns the whole content of path.
func (d *storageDriver) GetContent(ctx context.Context, path string) ([]byte, error) {
	if file, ok := pending.get(d.fullPath(path)); ok {
		return io.ReadAll(file.reader(0)) //nolint:wrapcheck // same as the filesystem driver
	}
	return d.Driver.GetContent(ctx, path) //nolint:wrapcheck // the registry checks for the driver's error types
}

// Reader returns the content of path from offset on.
func (d *storageDriver) Reader(ctx context.Context, path string, offset int64) (io.ReadCloser, error) {
	if file, ok := pending.get(d.fullPath(path)); ok {
		return io.NopCloser(file.reader(offset)), nil
	}
	return d.Driver.Reader(ctx, path, offset) //nolint:wrapcheck // the registry checks for the driver's error types
}

// Stat describes the file or directory at path.
func (d *storageDriver) Stat(ctx context.Context, path string) (driver.FileInfo, error) { //nolint:ireturn // required by driver.StorageDriver
	if file, ok := pending.get(d.fullPath(path)); ok {
		return file.info(path), nil
	}
	return d.Driver.Stat(ctx, path) //nolint:wrapcheck // the registry checks for the driver's error types
}

// PutContent stores content at path, atomically.
func (d *storageDriver) PutContent(ctx context.Context, path string, content []byte) error {
	dest := d.fullPath(path)
	tmp := dest + "." + uuid.NewString() + ".tmp"
	err := os.WriteFile(tmp, content, 0o666) //nolint:gosec // same mode as the filesystem driver
	if errors.Is(err, os.ErrNotExist) {
		if err = os.MkdirAll(filepath.Dir(dest), 0o777); err == nil { //nolint:gosec // same mode as the filesystem driver
			err = os.WriteFile(tmp, content, 0o666) //nolint:gosec // same mode as the filesystem driver
		}
	}
	if err == nil {
		err = os.Rename(tmp, dest)
	}
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("store %s: %w", path, err)
	}
	d.kept(path)
	return nil
}

// Writer returns a writer for the content of path, which the registry uses for uploads.
func (d *storageDriver) Writer(ctx context.Context, path string, appendTo bool) (driver.FileWriter, error) { //nolint:ireturn // required by driver.StorageDriver
	dest := d.fullPath(path)
	if err := os.MkdirAll(filepath.Dir(dest), 0o777); err != nil { //nolint:gosec // same mode as the filesystem driver
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	flags := os.O_WRONLY | os.O_CREATE
	if !appendTo {
		flags |= os.O_TRUNC
	}
	file, err := os.OpenFile(dest, flags, 0o666) //nolint:gosec // same mode as the filesystem driver
	if err != nil {
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	w, err := newFileWriter(file, appendTo)
	if err != nil {
		file.Close()
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	w.committed = func() { d.kept(path) }
	return w, nil
}

// Move is how the registry turns a finished upload into a blob.
func (d *storageDriver) Move(ctx context.Context, sourcePath, destPath string) error {
	if err := d.Driver.Move(ctx, sourcePath, destPath); err != nil {
		return err //nolint:wrapcheck // the registry checks for the driver's error types
	}
	d.kept(destPath)
	return nil
}

func (d *storageDriver) kept(path string) {
	if !strings.Contains(path, uploadsDir) {
		d.sync.add(d.fullPath(path))
	}
}
