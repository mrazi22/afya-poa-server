// Package blobs is the object store of the export bundles on a directory. The objects arrive sealed with the
// clinic's key, so the directory holds nothing readable; it is meant for one server and for tests, until an
// S3-compatible store replaces it behind the same port.
package blobs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

// Dir keeps objects as files under a root directory.
type Dir struct{ root string }

var _ ports.BundleStore = (*Dir)(nil)

// NewDir returns a store under root, which is made if it is not there.
func NewDir(root string) (*Dir, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("blobs: a directory is required")
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("blobs: make the directory: %w", err)
	}
	return &Dir{root: abs}, nil
}

// path turns a key into a file inside the root, refusing anything that would leave it.
func (d *Dir) path(key string) (string, error) {
	if key == "" || strings.HasPrefix(key, "/") || strings.Contains(key, "\\") || strings.Contains(key, "..") || strings.ContainsRune(key, 0) {
		return "", fmt.Errorf("blobs: the key %q is not allowed", key)
	}
	p := filepath.Join(d.root, filepath.FromSlash(key))
	if rel, err := filepath.Rel(d.root, p); err != nil || strings.HasPrefix(rel, "..") {
		return "", fmt.Errorf("blobs: the key %q leaves the store", key)
	}
	return p, nil
}

// Put implements ports.BundleStore: it writes a temporary file and renames it, so a reader never sees half an object.
func (d *Dir) Put(_ context.Context, key string, r io.Reader) error {
	p, err := d.path(key)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".put-*")
	if err != nil {
		return err
	}
	_, werr := io.Copy(tmp, r)
	cerr := tmp.Close()
	if err := errors.Join(werr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}

// Get implements ports.BundleStore.
func (d *Dir) Get(_ context.Context, key string) (io.ReadCloser, error) {
	p, err := d.path(key)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ports.ErrObjectNotFound
	}
	return f, err
}

// DeletePrefix implements ports.BundleStore: every object under the prefix goes, and so do the folders it leaves empty.
func (d *Dir) DeletePrefix(_ context.Context, prefix string) error {
	if !strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("blobs: the prefix %q must end with a slash", prefix)
	}
	p, err := d.path(strings.TrimSuffix(prefix, "/"))
	if err != nil {
		return err
	}
	if p == d.root {
		return errors.New("blobs: the whole store may not be deleted")
	}
	return os.RemoveAll(p)
}
