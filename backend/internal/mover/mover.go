// Package mover copies disks between their volumes and the backup store. It runs in a pod of its own, one at a time,
// with the volume and the backup's own folder of the store mounted, and nothing else. It reads and writes bytes only:
// it never looks inside a disk.
package mover

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

var (
	// ErrNoRoom is returned when the store has no room for the disk on top of what is to be kept free.
	ErrNoRoom = errors.New("the backup store has no room for this disk")
	// ErrChecksum is returned when what is read back is not what was written.
	ErrChecksum = errors.New("the backup's files are not the ones written")
	// ErrTargetSize is returned when the volume to fill is not the size of the backup's disk.
	ErrTargetSize = errors.New("the volume is not the size of the backup's disk")
	// ErrTargetHasData is returned, before anything is written, when the volume to fill is not blank.
	ErrTargetHasData = errors.New("the volume already holds data")
	// ErrOtherStore is returned when the store's mark is not the one the database knows, or there is none.
	ErrOtherStore = errors.New("the backup store is not the one this cloud's database knows")
)

// afterWrite runs on the target after it is written and synced, before it is read back: it drops the target from
// the page cache, so that the read back comes from the storage. Tests break the target there.
var afterWrite = dropCache

// beforeWrite runs once the target is found blank, before the first byte is written. Tests look there.
var beforeWrite = func() {}

// CheckMark says whether the store whose mark folder is dir carries the id the database knows.
func CheckMark(dir string, id string) error {
	got, err := os.ReadFile(filepath.Join(dir, markFile))
	if err != nil || id == "" || strings.TrimSpace(string(got)) != id {
		return ErrOtherStore
	}
	return nil
}

// The names in a backup's folder.
const (
	ManifestFile = "backup.json"
	diskFile     = "disk-0.img.gz"
	partial      = ".partial"
	markDir      = ".fjord-store"
	markFile     = "id"
	chunk        = 1 << 20
)

// Disk is one disk of a backup: its file, its size, and the SHA-256 of the disk as read and of the file as written.
type Disk struct {
	File       string `json:"file"`
	SizeBytes  int64  `json:"sizeBytes"`
	DiskSHA256 string `json:"diskSha256"`
	FileBytes  int64  `json:"fileBytes"`
	FileSHA256 string `json:"fileSha256"`
}

// Manifest is backup.json, written last: a folder without it holds no finished backup.
type Manifest struct {
	Version int    `json:"version"`
	Disks   []Disk `json:"disks"`
}

// Space is what statfs says of the store.
type Space struct{ Free, Total int64 }

// Options are how a copy goes.
type Options struct {
	// Space reads the room in the store; Backup only.
	Space func(path string) (Space, error)
	// ReservePercent of the store is kept free: Backup does not start, and stops, short of it.
	ReservePercent int64
	// CheckEvery is how many bytes are read between looks at the room, 64 MiB when 0.
	CheckEvery int64
	// ReadBytesPerSecond limits the reading of the disk or the file; 0 is no limit.
	ReadBytesPerSecond int64
	// Progress gets a line "progress <bytes of the disk done>" now and then.
	Progress io.Writer
}

func (o Options) checkEvery() int64 {
	if o.CheckEvery > 0 {
		return o.CheckEvery
	}
	return 64 << 20
}

// pacer sleeps so that reading stays under a rate.
type pacer struct {
	rate  int64
	start time.Time
	done  int64
}

func (p *pacer) wait(ctx context.Context, n int) error {
	p.done += int64(n)
	if p.rate <= 0 {
		return ctx.Err()
	}
	due := p.start.Add(time.Duration(float64(p.done) / float64(p.rate) * float64(time.Second)))
	if d := time.Until(due); d > 0 {
		select {
		case <-ctx.Done():
		case <-time.After(d):
		}
	}
	return ctx.Err()
}

// counter counts and hashes what goes through it.
type counter struct {
	w io.Writer
	h hash.Hash
	n int64
}

func (c *counter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	c.h.Write(b[:n])
	c.n += int64(n)
	return n, err
}

func (o Options) roomFor(dir string, more int64) error {
	s, err := o.Space(dir)
	if err != nil {
		return fmt.Errorf("read the room in the store: %w", err)
	}
	if s.Free-more < s.Total*o.ReservePercent/100 {
		return fmt.Errorf("%w: %d bytes free of %d, %d to keep free, %d more to write", ErrNoRoom, s.Free, s.Total, s.Total*o.ReservePercent/100, more)
	}
	return nil
}

// Backup copies the disk at src into dir, compressed, and writes backup.json last. It does not start unless the store
// has room for the whole disk uncompressed on top of the reserve, and stops when the room goes. Whatever way it fails,
// it leaves no file.
func Backup(ctx context.Context, src string, dir string, o Options) (Manifest, error) {
	in, err := os.Open(src)
	if err != nil {
		return Manifest{}, err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return Manifest{}, err
	}
	size := fi.Size()
	if err := o.roomFor(dir, size); err != nil {
		return Manifest{}, err
	}
	disk := Disk{File: diskFile}
	disk.FileBytes, disk.FileSHA256, err = writeAtomically(dir, diskFile, func(out io.Writer) (err error) {
		disk.SizeBytes, disk.DiskSHA256, err = compress(ctx, in, out, size, dir, o)
		return err
	})
	if err != nil {
		return Manifest{}, err
	}
	m := Manifest{Version: 1, Disks: []Disk{disk}}
	encoded, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return Manifest{}, err
	}
	if _, _, err := writeAtomically(dir, ManifestFile, func(out io.Writer) error { _, err := out.Write(encoded); return err }); err != nil {
		os.Remove(filepath.Join(dir, diskFile))
		return Manifest{}, err
	}
	return m, nil
}

// compress reads the disk, a chunk at a time, into gzip, and returns how much it read and the SHA-256 of that.
func compress(ctx context.Context, in io.Reader, out io.Writer, size int64, dir string, o Options) (int64, string, error) {
	z, err := gzip.NewWriterLevel(out, gzip.BestSpeed)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	pace := &pacer{rate: o.ReadBytesPerSecond, start: time.Now()}
	buf := make([]byte, chunk)
	var done, checked int64
	for {
		n, rerr := io.ReadFull(in, buf)
		if n > 0 {
			h.Write(buf[:n])
			if _, err := z.Write(buf[:n]); err != nil {
				return 0, "", err
			}
			done += int64(n)
			if done-checked >= o.checkEvery() {
				checked = done
				fmt.Fprintf(o.Progress, "progress %d\n", done)
				if err := o.roomFor(dir, 0); err != nil {
					return 0, "", err
				}
			}
			if err := pace.wait(ctx, n); err != nil {
				return 0, "", err
			}
		} else if err := ctx.Err(); err != nil {
			return 0, "", err
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return 0, "", rerr
		}
	}
	if done != size {
		return 0, "", fmt.Errorf("read %d bytes of a %d byte disk", done, size)
	}
	if err := z.Close(); err != nil {
		return 0, "", err
	}
	fmt.Fprintf(o.Progress, "progress %d\n", done)
	return done, hex.EncodeToString(h.Sum(nil)), nil
}

// writeAtomically writes name in dir through a partial file: synced, renamed, and the folder synced. It returns the
// file's size and SHA-256. On failure the partial file goes.
func writeAtomically(dir, name string, write func(io.Writer) error) (int64, string, error) {
	tmp := filepath.Join(dir, name+partial)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o660)
	if err != nil {
		return 0, "", err
	}
	c := &counter{w: f, h: sha256.New()}
	err = write(c)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, name))
	}
	if err == nil {
		err = syncDir(dir)
	}
	if err != nil {
		os.Remove(tmp)
		return 0, "", err
	}
	return c.n, hex.EncodeToString(c.h.Sum(nil)), nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func readManifest(dir string) (Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return Manifest{}, err
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("read %s: %w", ManifestFile, err)
	}
	if len(m.Disks) != 1 || m.Disks[0].File != diskFile {
		return Manifest{}, fmt.Errorf("%s names %d disks; one, %s, is expected", ManifestFile, len(m.Disks), diskFile)
	}
	return m, nil
}

// expand reads a disk file of dir and gives each chunk of the disk to each, then checks the disk's size and hash.
// Its progress is reported from base on.
func expand(ctx context.Context, dir string, d Disk, o Options, base int64, each func(off int64, b []byte) error) error {
	f, err := os.Open(filepath.Join(dir, d.File))
	if err != nil {
		return err
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrChecksum, err)
	}
	diskHash := sha256.New()
	pace := &pacer{rate: o.ReadBytesPerSecond, start: time.Now()}
	buf := make([]byte, chunk)
	var off, reported int64
	for {
		n, rerr := io.ReadFull(z, buf)
		if n > 0 {
			if off+int64(n) > d.SizeBytes {
				return fmt.Errorf("%w: the file holds more than the disk's %d bytes", ErrChecksum, d.SizeBytes)
			}
			diskHash.Write(buf[:n])
			if err := each(off, buf[:n]); err != nil {
				return err
			}
			off += int64(n)
			if o.Progress != nil && off-reported >= o.checkEvery() {
				reported = off
				fmt.Fprintf(o.Progress, "progress %d\n", base+off)
			}
			if err := pace.wait(ctx, n); err != nil {
				return err
			}
		} else if err := ctx.Err(); err != nil {
			return err
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			break
		}
		if rerr != nil {
			return fmt.Errorf("%w: %v", ErrChecksum, rerr)
		}
	}
	switch {
	case off != d.SizeBytes:
		return fmt.Errorf("%w: %d bytes of a %d byte disk", ErrChecksum, off, d.SizeBytes)
	case hex.EncodeToString(diskHash.Sum(nil)) != d.DiskSHA256:
		return fmt.Errorf("%w: the disk's SHA-256 differs", ErrChecksum)
	}
	if o.Progress != nil {
		fmt.Fprintf(o.Progress, "progress %d\n", base+off)
	}
	return nil
}

// Restore fills target, a blank disk the size of the backup's (as CDI makes one: sparse, all zeros), from the backup
// in dir. It first reads the whole target, and writes nothing when any byte of it is not zero: that is a volume that
// may hold someone's data. Chunks of zeros are not written, so the disk stays sparse. Then the target is synced, read
// back, and its SHA-256 checked. Whether it is fit to use is told by the error alone: on any, it is not.
func Restore(ctx context.Context, dir string, target string, o Options) error {
	m, err := readManifest(dir)
	if err != nil {
		return err
	}
	d := m.Disks[0]
	out, err := os.OpenFile(target, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer out.Close()
	fi, err := out.Stat()
	if err != nil {
		return err
	}
	if fi.Size() != d.SizeBytes {
		return fmt.Errorf("%w: %d bytes, the backup's disk %d", ErrTargetSize, fi.Size(), d.SizeBytes)
	}
	zero := make([]byte, chunk)
	if err := readDisk(ctx, out, o, 0, func(off int64, b []byte) error {
		if !bytes.Equal(b, zero[:len(b)]) {
			return fmt.Errorf("%w: a byte near offset %d is not zero; nothing was written", ErrTargetHasData, off)
		}
		return nil
	}); err != nil {
		return err
	}
	// From here on what is on the target is ours: the line may delete it when the restore is cancelled.
	fmt.Fprintln(o.Progress, "blank")
	beforeWrite()
	if err := expand(ctx, dir, d, o, d.SizeBytes, func(off int64, b []byte) error {
		if bytes.Equal(b, zero[:len(b)]) {
			return nil
		}
		_, err := out.WriteAt(b, off)
		return err
	}); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := afterWrite(out); err != nil {
		return err
	}
	h := sha256.New()
	if err := readDisk(ctx, out, o, 2*d.SizeBytes, func(_ int64, b []byte) error {
		h.Write(b)
		return nil
	}); err != nil {
		return err
	}
	if hex.EncodeToString(h.Sum(nil)) != d.DiskSHA256 {
		return fmt.Errorf("%w: the volume read back is not the backup's disk", ErrChecksum)
	}
	return nil
}

// readDisk reads all of f from its start at the read limit, giving each chunk to each, and reports its progress
// from base on.
func readDisk(ctx context.Context, f *os.File, o Options, base int64, each func(off int64, b []byte) error) error {
	pace := &pacer{rate: o.ReadBytesPerSecond, start: time.Now()}
	buf := make([]byte, chunk)
	var off, reported int64
	for {
		n, err := f.ReadAt(buf, off)
		if n > 0 {
			if err := each(off, buf[:n]); err != nil {
				return err
			}
			off += int64(n)
			if o.Progress != nil && off-reported >= o.checkEvery() {
				reported = off
				fmt.Fprintf(o.Progress, "progress %d\n", base+off)
			}
			if err := pace.wait(ctx, n); err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// Delete removes everything in a backup's folder, which is the mount point and so stays itself.
func Delete(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return syncDir(dir)
}

// CheckResult is what Check finds in the store.
type CheckResult struct {
	StoreID    string   `json:"storeId"`
	Present    []string `json:"present"`
	FreeBytes  int64    `json:"freeBytes"`
	TotalBytes int64    `json:"totalBytes"`
}

// WriteLines writes a check as the mover tells it: a "present" line for each backup, then "result" with their count.
func (r CheckResult) WriteLines(w io.Writer) error {
	for _, p := range r.Present {
		if _, err := fmt.Fprintf(w, "present %s\n", p); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(struct {
		StoreID    string `json:"storeId"`
		Count      int    `json:"count"`
		FreeBytes  int64  `json:"freeBytes"`
		TotalBytes int64  `json:"totalBytes"`
	}{r.StoreID, len(r.Present), r.FreeBytes, r.TotalBytes})
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "result %s\n", encoded)
	return err
}

// Check reads the store's mark, writing a new one when mark is set and there is none, and lists "<project>/<backup>"
// for each backup.json two folders down. It reads no file but the mark.
func Check(root string, mark bool, space func(string) (Space, error)) (CheckResult, error) {
	var r CheckResult
	id, err := os.ReadFile(filepath.Join(root, markDir, markFile))
	switch {
	case err == nil:
		r.StoreID = strings.TrimSpace(string(id))
	case errors.Is(err, os.ErrNotExist) && mark:
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return r, err
		}
		if err := os.MkdirAll(filepath.Join(root, markDir), 0o770); err != nil {
			return r, err
		}
		r.StoreID = hex.EncodeToString(b)
		if _, _, err := writeAtomically(filepath.Join(root, markDir), markFile, func(w io.Writer) error {
			_, err := io.WriteString(w, r.StoreID+"\n")
			return err
		}); err != nil {
			return r, err
		}
	case !errors.Is(err, os.ErrNotExist):
		return r, err
	}
	found, err := filepath.Glob(filepath.Join(root, "*", "*", ManifestFile))
	if err != nil {
		return r, err
	}
	r.Present = []string{}
	for _, f := range found {
		rel, err := filepath.Rel(root, filepath.Dir(f))
		if err != nil || strings.HasPrefix(rel, ".") {
			continue
		}
		r.Present = append(r.Present, filepath.ToSlash(rel))
	}
	sort.Strings(r.Present)
	s, err := space(root)
	if err != nil {
		return r, err
	}
	r.FreeBytes, r.TotalBytes = s.Free, s.Total
	return r, nil
}
