package mover

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const mib = 1 << 20

// disk writes a small raw disk: a few MiB with data in some blocks and zeros elsewhere.
func disk(t *testing.T, dir string, size int64) (string, []byte) {
	t.Helper()
	b := make([]byte, size)
	for i := int64(0); i < size; i += 3 * mib {
		copy(b[i:], bytes.Repeat([]byte("fjord"), 1000))
	}
	path := filepath.Join(dir, "disk.img")
	if err := os.WriteFile(path, b, 0o660); err != nil {
		t.Fatal(err)
	}
	return path, b
}

func plenty(string) (Space, error) { return Space{Free: 1 << 40, Total: 1 << 41}, nil }

func backupOpts(out *bytes.Buffer) Options {
	return Options{Space: plenty, ReservePercent: 20, Progress: out}
}

func TestBackupThenRestore(t *testing.T) {
	src, want := disk(t, t.TempDir(), 7*mib)
	store := t.TempDir()
	var log bytes.Buffer
	m, err := Backup(context.Background(), src, store, backupOpts(&log))
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(want)
	if len(m.Disks) != 1 || m.Disks[0].SizeBytes != 7*mib || m.Disks[0].DiskSHA256 != hex.EncodeToString(sum[:]) {
		t.Fatalf("manifest %+v", m)
	}
	// Only the finished files are left, and backup.json says what Backup returned.
	entries, _ := os.ReadDir(store)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != "backup.json,disk-0.img.gz" {
		t.Fatalf("store holds %v", names)
	}
	var onDisk Manifest
	raw, _ := os.ReadFile(filepath.Join(store, "backup.json"))
	if err := json.Unmarshal(raw, &onDisk); err != nil || onDisk.Disks[0] != m.Disks[0] {
		t.Fatalf("backup.json %s %v", raw, err)
	}
	if fi, _ := os.Stat(filepath.Join(store, "disk-0.img.gz")); fi.Size() != m.Disks[0].FileBytes || fi.Size() >= 7*mib {
		t.Fatalf("file %d, manifest %d", fi.Size(), m.Disks[0].FileBytes)
	}
	if !strings.Contains(log.String(), "progress 7340032\n") {
		t.Fatalf("no final progress in %q", log.String())
	}

	// A blank disk of the same size, as CDI makes it, is filled with the same bytes.
	target := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(target, nil, 0o660); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(target, 7*mib); err != nil {
		t.Fatal(err)
	}
	log.Reset()
	if err := Restore(context.Background(), store, target, Options{Progress: &log, CheckEvery: mib}); err != nil {
		t.Fatal(err)
	}
	// Progress goes on through the three passes, reading the target, writing it and reading it back, so a long one
	// is not taken for stalled.
	for _, at := range []string{"progress 1048576\n", "progress 8388608\n", "progress 15728640\n", "progress 22020096\n"} {
		if !strings.Contains(log.String(), at) {
			t.Fatalf("no %q in %q", at, log.String())
		}
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, want) {
		t.Fatal("restored disk differs")
	}
}

// A changed file in the store fails the restore.
func TestRestoreRefusesAChangedFile(t *testing.T) {
	src, _ := disk(t, t.TempDir(), 4*mib)
	store := t.TempDir()
	if _, err := Backup(context.Background(), src, store, backupOpts(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	// Another backup's file in place of this one's: valid gzip, other bytes.
	other := t.TempDir()
	src2, _ := disk(t, t.TempDir(), 4*mib)
	if err := os.WriteFile(src2, bytes.Repeat([]byte{7}, 4*mib), 0o660); err != nil {
		t.Fatal(err)
	}
	if _, err := Backup(context.Background(), src2, other, backupOpts(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	swapped, _ := os.ReadFile(filepath.Join(other, "disk-0.img.gz"))
	if err := os.WriteFile(filepath.Join(store, "disk-0.img.gz"), swapped, 0o660); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "disk.img")
	os.WriteFile(target, nil, 0o660)
	os.Truncate(target, 4*mib)
	if err := Restore(context.Background(), store, target, Options{Progress: &bytes.Buffer{}}); !errors.Is(err, ErrChecksum) {
		t.Fatalf("restore: %v", err)
	}
}

// A blank target is made the backup's size, smaller or larger than CDI or KubeVirt left it, as long as its volume holds
// that much. One its volume cannot hold, one whose volume's size is not known and would grow, and one that is not blank
// are not written to, and are told so before "blank".
func TestRestoreFitsTheTargetToTheBackup(t *testing.T) {
	src, _ := disk(t, t.TempDir(), 4*mib)
	store := t.TempDir()
	if _, err := Backup(context.Background(), src, store, backupOpts(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		size, capacity int64
		want           error
	}{
		"smaller":            {3 * mib, 8 * mib, nil},
		"larger":             {6 * mib, 8 * mib, nil},
		"just its volume":    {3 * mib, 4 * mib, nil},
		"past its volume":    {2 * mib, 4*mib - 1, ErrTargetSize},
		"volume not known":   {2 * mib, 0, ErrTargetSize},
		"not known, smaller": {6 * mib, 0, nil},
	} {
		t.Run(name, func(t *testing.T) {
			target := blank(t, c.size)
			var progress bytes.Buffer
			o := Options{Progress: &progress}
			if c.capacity > 0 {
				o.TargetBytes = []int64{c.capacity}
			}
			err := Restore(context.Background(), store, target, o)
			if !errors.Is(err, c.want) || c.want == nil && err != nil {
				t.Fatalf("restore: %v", err)
			}
			fi, _ := os.Stat(target)
			if c.want != nil {
				if fi.Size() != c.size || strings.Contains(progress.String(), "blank\n") {
					t.Fatalf("written to: %d bytes, %q", fi.Size(), progress.String())
				}
				return
			}
			if fi.Size() != 4*mib {
				t.Fatalf("%d bytes", fi.Size())
			}
		})
	}
	target := filepath.Join(t.TempDir(), "disk.img")
	os.WriteFile(target, []byte("keep"), 0o660)
	if err := Restore(context.Background(), store, target, Options{Progress: &bytes.Buffer{}, TargetBytes: []int64{8 * mib}}); !errors.Is(err, ErrTargetHasData) {
		t.Fatalf("restore over data: %v", err)
	}
	if got, _ := os.ReadFile(target); string(got) != "keep" {
		t.Fatalf("target changed: %q", got)
	}
}

// Without room for the whole disk on top of the reserve, nothing is written; and when the room goes while writing,
// the partial file goes too.
func TestBackupNeedsRoom(t *testing.T) {
	src, _ := disk(t, t.TempDir(), 4*mib)
	store := t.TempDir()
	tight := func(string) (Space, error) { return Space{Free: 4*mib + 19*mib, Total: 100 * mib}, nil }
	if _, err := Backup(context.Background(), src, store, Options{Space: tight, ReservePercent: 20, Progress: &bytes.Buffer{}}); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("tight: %v", err)
	}
	if entries, _ := os.ReadDir(store); len(entries) != 0 {
		t.Fatalf("left %d files", len(entries))
	}
	calls := 0
	shrinking := func(string) (Space, error) {
		calls++
		if calls > 1 {
			return Space{Free: 1 * mib, Total: 100 * mib}, nil
		}
		return Space{Free: 100 * mib, Total: 100 * mib}, nil
	}
	if _, err := Backup(context.Background(), src, store, Options{Space: shrinking, ReservePercent: 20, CheckEvery: mib, Progress: &bytes.Buffer{}}); !errors.Is(err, ErrNoRoom) {
		t.Fatalf("shrinking: %v", err)
	}
	if entries, _ := os.ReadDir(store); len(entries) != 0 {
		t.Fatalf("left %d files after the room went", len(entries))
	}
}

// A cancelled copy leaves no partial file.
func TestBackupCancelled(t *testing.T) {
	src, _ := disk(t, t.TempDir(), 4*mib)
	store := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Backup(ctx, src, store, backupOpts(&bytes.Buffer{})); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
	if entries, _ := os.ReadDir(store); len(entries) != 0 {
		t.Fatalf("left %d files", len(entries))
	}
}

// Delete removes what is in the backup's folder, and nothing else; an empty one is fine.
func TestDelete(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "b")
	os.MkdirAll(filepath.Join(dir, "sub"), 0o770)
	os.WriteFile(filepath.Join(dir, "backup.json"), []byte("{}"), 0o660)
	os.WriteFile(filepath.Join(dir, "sub", "x"), []byte("x"), 0o660)
	os.WriteFile(filepath.Join(root, "other"), []byte("x"), 0o660)
	if err := Delete(dir); err != nil {
		t.Fatal(err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("left %d", len(entries))
	}
	if _, err := os.Stat(filepath.Join(root, "other")); err != nil {
		t.Fatalf("other file: %v", err)
	}
	if err := Delete(dir); err != nil {
		t.Fatalf("again: %v", err)
	}
}

// Check reads the mark, writing one only when asked to and none is there, and lists the backups whose backup.json is
// there, two folders down.
func TestCheck(t *testing.T) {
	root := t.TempDir()
	os.MkdirAll(filepath.Join(root, "platform", "b1"), 0o770)
	os.MkdirAll(filepath.Join(root, "platform", "b2"), 0o770)
	os.MkdirAll(filepath.Join(root, "data", "b3"), 0o770)
	os.WriteFile(filepath.Join(root, "platform", "b1", "backup.json"), []byte("{}"), 0o660)
	os.WriteFile(filepath.Join(root, "data", "b3", "backup.json"), []byte("{}"), 0o660)
	r, err := Check(root, false, plenty)
	if err != nil || r.StoreID != "" {
		t.Fatalf("no mark, not asked: %+v %v", r, err)
	}
	r, err = Check(root, true, plenty)
	if err != nil || len(r.StoreID) != 32 {
		t.Fatalf("marked: %+v %v", r, err)
	}
	again, _ := Check(root, true, plenty)
	if again.StoreID != r.StoreID {
		t.Fatalf("mark changed: %s %s", again.StoreID, r.StoreID)
	}
	if strings.Join(again.Present, ",") != "data/b3,platform/b1" || again.FreeBytes != 1<<40 {
		t.Fatalf("found %+v", again)
	}
}

// blank makes a target as CDI does: sparse, all zeros.
func blank(t *testing.T, size int64) string {
	t.Helper()
	target := filepath.Join(t.TempDir(), "disk.img")
	if err := os.WriteFile(target, nil, 0o660); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(target, size); err != nil {
		t.Fatal(err)
	}
	return target
}

// A target that holds any data is not written to at all: it may be a volume in use, as after the database went back to
// a time when its restore still waited.
func TestRestoreRefusesADiskWithData(t *testing.T) {
	src, _ := disk(t, t.TempDir(), 4*mib)
	store := t.TempDir()
	if _, err := Backup(context.Background(), src, store, backupOpts(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	target := blank(t, 4*mib)
	f, _ := os.OpenFile(target, os.O_RDWR, 0)
	f.WriteAt([]byte{1}, 4*mib-1) // one byte, at the very end
	f.Close()
	before, _ := os.ReadFile(target)
	var progress bytes.Buffer
	if err := Restore(context.Background(), store, target, Options{Progress: &progress}); !errors.Is(err, ErrTargetHasData) {
		t.Fatalf("restore: %v", err)
	}
	if after, _ := os.ReadFile(target); !bytes.Equal(after, before) {
		t.Fatal("the target was written to")
	}
	if strings.Contains(progress.String(), "blank\n") {
		t.Fatal("told blank")
	}
}

// A restore tells, on a line of its own, that it found the disk blank, before it writes the first byte: until then a
// cancel must not delete what may be someone's data.
func TestRestoreTellsBlankBeforeWriting(t *testing.T) {
	src, _ := disk(t, t.TempDir(), 4*mib)
	store := t.TempDir()
	if _, err := Backup(context.Background(), src, store, backupOpts(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	target := blank(t, 4*mib)
	var progress bytes.Buffer
	defer func() { beforeWrite = func() {} }()
	beforeWrite = func() {
		if strings.Count(progress.String(), "blank\n") != 1 {
			t.Errorf("writing without telling blank: %q", progress.String())
		}
	}
	if err := Restore(context.Background(), store, target, Options{Progress: &progress}); err != nil {
		t.Fatal(err)
	}
}

// What was written is read back from the target and checked: a disk that does not keep what it is given fails.
func TestRestoreReadsBackWhatItWrote(t *testing.T) {
	src, _ := disk(t, t.TempDir(), 4*mib)
	store := t.TempDir()
	if _, err := Backup(context.Background(), src, store, backupOpts(&bytes.Buffer{})); err != nil {
		t.Fatal(err)
	}
	target := blank(t, 4*mib)
	defer func() { afterWrite = dropCache }()
	afterWrite = func(f *os.File) error {
		_, err := f.WriteAt([]byte("lost"), mib)
		return err
	}
	// The backup's file was read whole and matched; it is the volume that does not hold what was written to it.
	if err := Restore(context.Background(), store, target, Options{Progress: &bytes.Buffer{}}); !errors.Is(err, ErrReadBack) ||
		errors.Is(err, ErrChecksum) {
		t.Fatalf("restore: %v", err)
	}
}

// Copies go only into the store this database knows: one whose mark is another's, or missing, is not touched.
func TestMarkMustMatch(t *testing.T) {
	root := t.TempDir()
	if _, err := Check(root, true, plenty); err != nil {
		t.Fatal(err)
	}
	got, err := Check(root, false, plenty)
	if err != nil {
		t.Fatal(err)
	}
	mark := filepath.Join(root, ".fjord-store")
	if err := CheckMark(mark, got.StoreID); err != nil {
		t.Fatalf("own mark: %v", err)
	}
	if err := CheckMark(mark, "another"); !errors.Is(err, ErrOtherStore) {
		t.Fatalf("other mark: %v", err)
	}
	if err := CheckMark(t.TempDir(), got.StoreID); !errors.Is(err, ErrOtherStore) {
		t.Fatalf("no mark: %v", err)
	}
	if err := CheckMark(mark, ""); !errors.Is(err, ErrOtherStore) {
		t.Fatalf("no id: %v", err)
	}
}

// A check is written one backup a line, then its result with how many there were, so a long list fits in a log and a
// cut one is told.
func TestCheckLines(t *testing.T) {
	var out bytes.Buffer
	r := CheckResult{StoreID: "s", Present: []string{"p/a", "p/b"}, FreeBytes: 1, TotalBytes: 2}
	if err := r.WriteLines(&out); err != nil {
		t.Fatal(err)
	}
	if out.String() != "present p/a\npresent p/b\nresult {\"storeId\":\"s\",\"count\":2,\"freeBytes\":1,\"totalBytes\":2}\n" {
		t.Fatalf("%q", out.String())
	}
}
