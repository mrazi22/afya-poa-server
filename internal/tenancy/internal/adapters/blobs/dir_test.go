package blobs_test

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/adapters/blobs"
	"github.com/mrazi22/afya-poa-server/internal/tenancy/internal/ports"
)

func newDir(t *testing.T) (*blobs.Dir, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "store")
	d, err := blobs.NewDir(root)
	if err != nil {
		t.Fatal(err)
	}
	return d, root
}

func read(t *testing.T, d *blobs.Dir, key string) string {
	t.Helper()
	r, err := d.Get(context.Background(), key)
	if err != nil {
		t.Fatalf("Get %s: %v", key, err)
	}
	defer r.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

func TestAnObjectIsKeptAndReadBackAndPutReplacesIt(t *testing.T) {
	d, _ := newDir(t)
	ctx := context.Background()
	if err := d.Put(ctx, "clinics/a/exports/b/intake/patients.ndjson", strings.NewReader("one")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, d, "clinics/a/exports/b/intake/patients.ndjson"); got != "one" {
		t.Errorf("read %q", got)
	}
	if err := d.Put(ctx, "clinics/a/exports/b/intake/patients.ndjson", strings.NewReader("two")); err != nil {
		t.Fatal(err)
	}
	if got := read(t, d, "clinics/a/exports/b/intake/patients.ndjson"); got != "two" {
		t.Errorf("replaced %q", got)
	}
	if _, err := d.Get(ctx, "clinics/a/none"); !errors.Is(err, ports.ErrObjectNotFound) {
		t.Errorf("a missing object: %v", err)
	}
}

type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("the source broke") }

func TestAPutThatFailsLeavesNeitherAPartialObjectNorATemporaryFile(t *testing.T) {
	d, root := newDir(t)
	ctx := context.Background()
	if err := d.Put(ctx, "k/a", strings.NewReader("whole")); err != nil {
		t.Fatal(err)
	}
	if err := d.Put(ctx, "k/a", io.MultiReader(strings.NewReader("par"), failingReader{})); err == nil {
		t.Fatal("a broken source was accepted")
	}
	if got := read(t, d, "k/a"); got != "whole" {
		t.Errorf("the old object was damaged: %q", got)
	}
	entries, _ := os.ReadDir(filepath.Join(root, "k"))
	if len(entries) != 1 {
		t.Errorf("%d files left in the folder", len(entries))
	}
}

func TestAKeyThatWouldLeaveTheStoreIsRefused(t *testing.T) {
	d, root := newDir(t)
	ctx := context.Background()
	outside := filepath.Join(filepath.Dir(root), "outside.txt")
	for _, key := range []string{"", "/etc/passwd", "../outside.txt", "a/../../outside.txt", "a\\b", "a/..", "x\x00y"} {
		if err := d.Put(ctx, key, strings.NewReader("x")); err == nil {
			t.Errorf("Put %q accepted", key)
		}
		if _, err := d.Get(ctx, key); err == nil || errors.Is(err, ports.ErrObjectNotFound) {
			t.Errorf("Get %q: %v", key, err)
		}
	}
	if _, err := os.Stat(outside); err == nil {
		t.Error("a file was written outside the store")
	}
}

func TestDeletingAPrefixRemovesOnlyThatPrefixAndTheEmptyFoldersItLeaves(t *testing.T) {
	d, root := newDir(t)
	ctx := context.Background()
	for _, k := range []string{"clinics/a/exports/1/x", "clinics/a/exports/1/y/z", "clinics/a/exports/2/x", "clinics/ab/exports/1/x"} {
		if err := d.Put(ctx, k, strings.NewReader(k)); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.DeletePrefix(ctx, "clinics/a/"); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{"clinics/a/exports/1/x", "clinics/a/exports/1/y/z", "clinics/a/exports/2/x"} {
		if _, err := d.Get(ctx, gone); !errors.Is(err, ports.ErrObjectNotFound) {
			t.Errorf("%s: %v", gone, err)
		}
	}
	if got := read(t, d, "clinics/ab/exports/1/x"); got != "clinics/ab/exports/1/x" {
		t.Error("a neighbour that shares the start of the name was deleted")
	}
	if _, err := os.Stat(filepath.Join(root, "clinics", "a")); err == nil {
		t.Error("an empty folder was left")
	}
	// Nothing there is not an error: erasing again must work.
	if err := d.DeletePrefix(ctx, "clinics/a/"); err != nil {
		t.Errorf("deleting what is gone: %v", err)
	}
	for _, bad := range []string{"", "/", "clinics/ab", "../", "clinics/../"} {
		if err := d.DeletePrefix(ctx, bad); err == nil {
			t.Errorf("DeletePrefix %q accepted", bad)
		}
	}
	if got := read(t, d, "clinics/ab/exports/1/x"); got == "" {
		t.Error("a refused delete removed something")
	}
}

func TestADirectoryIsRequired(t *testing.T) {
	if _, err := blobs.NewDir("  "); err == nil {
		t.Error("an empty directory name was accepted")
	}
}
