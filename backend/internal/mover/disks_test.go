package mover

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A VM's disks go in one backup, one file each, and come back each to its own blank disk; progress runs on through
// all of them.
func TestBackupDisksThenRestoreDisks(t *testing.T) {
	root, wantRoot := disk(t, t.TempDir(), 5*mib)
	data, wantData := disk(t, t.TempDir(), 3*mib)
	store := t.TempDir()
	var log bytes.Buffer
	m, err := BackupDisks(context.Background(), []string{root, data}, store, Options{Space: plenty, ReservePercent: 20, Progress: &log, CheckEvery: mib})
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Disks) != 2 || m.Disks[0].File != "disk-0.img.gz" || m.Disks[1].File != "disk-1.img.gz" ||
		m.Disks[0].SizeBytes != 5*mib || m.Disks[1].SizeBytes != 3*mib {
		t.Fatalf("manifest %+v", m)
	}
	if !strings.Contains(log.String(), "progress 8388608\n") || strings.Contains(log.String(), "progress 9437184\n") {
		t.Fatalf("progress does not run on to 8 MiB: %q", log.String())
	}
	targets := []string{blank(t, 5*mib), blank(t, 3*mib)}
	log.Reset()
	if err := RestoreDisks(context.Background(), store, targets, Options{Progress: &log, CheckEvery: mib}); err != nil {
		t.Fatal(err)
	}
	if strings.Count(log.String(), "blank\n") != 1 {
		t.Fatalf("blank told %d times: %q", strings.Count(log.String(), "blank\n"), log.String())
	}
	// Three passes over 8 MiB: read the targets, write them, read them back.
	if !strings.Contains(log.String(), "progress 25165824\n") {
		t.Fatalf("no final progress in %q", log.String())
	}
	for i, want := range [][]byte{wantRoot, wantData} {
		if got, _ := os.ReadFile(targets[i]); !bytes.Equal(got, want) {
			t.Fatalf("disk %d differs", i)
		}
	}
}

// Every target is read before any is written: one with data stops it all, says which, and nothing is written.
func TestRestoreDisksRefusesWhenAnyHasData(t *testing.T) {
	root, _ := disk(t, t.TempDir(), 2*mib)
	data, _ := disk(t, t.TempDir(), 2*mib)
	store := t.TempDir()
	if _, err := BackupDisks(context.Background(), []string{root, data}, store, backupOpts(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	targets := []string{blank(t, 2*mib), blank(t, 2*mib)}
	f, _ := os.OpenFile(targets[1], os.O_RDWR, 0)
	f.WriteAt([]byte{1}, mib)
	f.Close()
	var progress bytes.Buffer
	err := RestoreDisks(context.Background(), store, targets, Options{Progress: &progress})
	if !errors.Is(err, ErrTargetHasData) || !strings.Contains(err.Error(), "disk 1") {
		t.Fatalf("restore: %v", err)
	}
	if got, _ := os.ReadFile(targets[0]); !bytes.Equal(got, make([]byte, 2*mib)) {
		t.Fatal("the blank disk was written to")
	}
	if strings.Contains(progress.String(), "blank\n") {
		t.Fatal("told blank")
	}
}

// The sizes of the volumes to fill come as numbers split by commas; none given is none known.
func TestParseSizes(t *testing.T) {
	for in, want := range map[string][]int64{"": nil, "10737418240": {10 << 30}, "10737418240,2147483648": {10 << 30, 2 << 30}} {
		if got, err := ParseSizes(in); err != nil || !slices.Equal(got, want) {
			t.Errorf("%q: %v %v", in, got, err)
		}
	}
	for _, in := range []string{"x", "1,,2", "-1", "0"} {
		if _, err := ParseSizes(in); err == nil {
			t.Errorf("%q: no error", in)
		}
	}
}

// A restore takes as many disks as the backup has, each of its disk's size.
func TestRestoreDisksWantsEachDisk(t *testing.T) {
	root, _ := disk(t, t.TempDir(), 2*mib)
	data, _ := disk(t, t.TempDir(), mib)
	store := t.TempDir()
	if _, err := BackupDisks(context.Background(), []string{root, data}, store, backupOpts(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	if err := RestoreDisks(context.Background(), store, []string{blank(t, 2*mib)}, Options{Progress: &bytes.Buffer{}}); err == nil {
		t.Fatal("one target for two disks")
	}
	o := Options{Progress: &bytes.Buffer{}, TargetBytes: []int64{2 * mib, mib / 2}}
	if err := RestoreDisks(context.Background(), store, []string{blank(t, 2*mib), blank(t, mib/2)}, o); !errors.Is(err, ErrTargetSize) {
		t.Fatalf("a disk past its volume: %v", err)
	}
	o.TargetBytes = []int64{2 * mib}
	if err := RestoreDisks(context.Background(), store, []string{blank(t, 2*mib), blank(t, mib)}, o); err == nil {
		t.Fatal("one volume size for two disks")
	}
	o.TargetBytes = []int64{2 * mib, 2 * mib}
	if err := RestoreDisks(context.Background(), store, []string{blank(t, mib), blank(t, 2*mib)}, o); err != nil {
		t.Fatalf("disks of other sizes their volumes hold: %v", err)
	}
}

// Room is wanted for all the disks before the first is read, and a failure on any leaves no file.
func TestBackupDisksLeavesNothingWhenOneFails(t *testing.T) {
	root, _ := disk(t, t.TempDir(), 4*mib)
	data, _ := disk(t, t.TempDir(), 4*mib)
	store := t.TempDir()
	room := func(string) (Space, error) { return Space{Free: 4*mib + 20*mib, Total: 100 * mib}, nil } // one disk fits, two do not
	if _, err := BackupDisks(context.Background(), []string{root, data}, store, Options{Space: room, ReservePercent: 20, Progress: &bytes.Buffer{}}); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("room for one: %v", err)
	}
	if entries, _ := os.ReadDir(store); len(entries) != 0 {
		t.Fatalf("left %d files", len(entries))
	}
	if _, err := BackupDisks(context.Background(), []string{root, filepath.Join(t.TempDir(), "gone.img")}, store, backupOpts(&bytes.Buffer{})); err == nil {
		t.Fatal("a missing disk")
	}
	if entries, _ := os.ReadDir(store); len(entries) != 0 {
		t.Fatalf("left %d files after the second disk failed", len(entries))
	}
}
