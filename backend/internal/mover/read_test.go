package mover

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// backedUp makes a backup of a small disk and a blank target to restore it to.
func backedUp(t *testing.T) (store, target string) {
	t.Helper()
	src, _ := disk(t, t.TempDir(), 4*mib)
	store = t.TempDir()
	if _, err := Backup(context.Background(), src, store, backupOpts(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	target = filepath.Join(t.TempDir(), "disk.img")
	os.WriteFile(target, nil, 0o660)
	os.Truncate(target, 4*mib)
	return store, target
}

// A disk file that is damaged is told as not the one written: one that is not gzip, one whose bytes changed, one cut
// short.
func TestRestoreTellsADamagedFile(t *testing.T) {
	for name, damage := range map[string]func(b []byte) []byte{
		"not gzip": func(b []byte) []byte { return bytes.Repeat([]byte("x"), len(b)) },
		"changed": func(b []byte) []byte {
			c := bytes.Clone(b)
			for i := 40; i < len(c)-20; i += 97 {
				c[i] ^= 0xff
			}
			return c
		},
		"cut short": func(b []byte) []byte { return b[:len(b)/2] },
	} {
		t.Run(name, func(t *testing.T) {
			store, target := backedUp(t)
			file := filepath.Join(store, "disk-0.img.gz")
			b, _ := os.ReadFile(file)
			if err := os.WriteFile(file, damage(b), 0o660); err != nil {
				t.Fatal(err)
			}
			if err := Restore(context.Background(), store, target, Options{Progress: &bytes.Buffer{}}); !errors.Is(err, ErrChecksum) ||
				errors.Is(err, ErrStoreRead) {
				t.Fatalf("restore: %v", err)
			}
		})
	}
}

// A disk file the store fails to give, at its start or on the way, is a read that failed, not a file that differs: the
// backup may be whole, and is not to be taken for a damaged one.
func TestRestoreTellsAFailedReadFromADamagedFile(t *testing.T) {
	defer func(o func(string) (io.ReadCloser, error)) { openDiskFile = o }(openDiskFile)
	for name, after := range map[string]int64{"at its start": 0, "on the way": 64 << 10} {
		t.Run(name, func(t *testing.T) {
			store, target := backedUp(t)
			openDiskFile = func(path string) (io.ReadCloser, error) {
				f, err := os.Open(path)
				if err != nil {
					return nil, err
				}
				return failingAfter{io.LimitReader(f, after), f}, nil
			}
			err := Restore(context.Background(), store, target, Options{Progress: &bytes.Buffer{}})
			if !errors.Is(err, ErrStoreRead) || errors.Is(err, ErrChecksum) || !errors.Is(err, syscall.ESTALE) {
				t.Fatalf("restore: %v", err)
			}
		})
	}
}

// failingAfter gives what its reader gives, then fails as a share of the store that went away does.
type failingAfter struct {
	r io.Reader
	io.Closer
}

func (f failingAfter) Read(b []byte) (int, error) {
	n, err := f.r.Read(b)
	if err == io.EOF {
		return n, &os.PathError{Op: "read", Path: "disk-0.img.gz", Err: syscall.ESTALE}
	}
	return n, err
}

// A backup's file or its list that the store fails to open is a read that failed too; one that is not there is not.
func TestOpeningAFileTheStoreFailsToGiveIsAFailedRead(t *testing.T) {
	defer func(o func(string) (io.ReadCloser, error), r func(string) ([]byte, error)) {
		openDiskFile, readManifestFile = o, r
	}(openDiskFile, readManifestFile)
	stale := &os.PathError{Op: "open", Path: "x", Err: syscall.ESTALE}
	for name, broken := range map[string]func(){
		"disk file": func() { openDiskFile = func(string) (io.ReadCloser, error) { return nil, stale } },
		"list":      func() { readManifestFile = func(string) ([]byte, error) { return nil, stale } },
	} {
		t.Run(name, func(t *testing.T) {
			openDiskFile, readManifestFile = func(p string) (io.ReadCloser, error) { return os.Open(p) }, os.ReadFile
			store, target := backedUp(t)
			broken()
			err := Restore(context.Background(), store, target, Options{Progress: &bytes.Buffer{}})
			if !errors.Is(err, ErrStoreRead) || !errors.Is(err, syscall.ESTALE) {
				t.Fatalf("restore: %v", err)
			}
		})
	}
	t.Run("not there", func(t *testing.T) {
		openDiskFile, readManifestFile = func(p string) (io.ReadCloser, error) { return os.Open(p) }, os.ReadFile
		store, target := backedUp(t)
		os.Remove(filepath.Join(store, "disk-0.img.gz"))
		if err := Restore(context.Background(), store, target, Options{Progress: &bytes.Buffer{}}); errors.Is(err, ErrStoreRead) ||
			!errors.Is(err, os.ErrNotExist) {
			t.Fatalf("restore: %v", err)
		}
	})
}
