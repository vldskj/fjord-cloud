// Package mover copies disks between their volumes and the backup store. It runs in a pod of its own, one at a time,
// with the volume and the backup's own folder of the store mounted, and nothing else. It reads and writes bytes only:
// it never looks inside a disk.
package mover

import (
	"bytes"
	"compress/flate"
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
	"strconv"
	"strings"
	"time"
)

var (
	// ErrNoRoom is returned when the store has no room for the disk on top of what is to be kept free.
	ErrNoRoom = errors.New("the backup store has no room for this disk")
	// ErrChecksum is returned when what is read back is not what was written.
	ErrChecksum = errors.New("the backup's files are not the ones written")
	// ErrTargetSize is returned when the volume to fill cannot hold the backup's disk.
	ErrTargetSize = errors.New("the volume cannot hold the backup's disk")
	// ErrTargetHasData is returned, before anything is written, when the volume to fill is not blank.
	ErrTargetHasData = errors.New("the volume already holds data")
	// ErrStoreRead is returned when the store fails to give a backup's file, as when its share went away for a while:
	// the file may well be whole, unlike one with ErrChecksum.
	ErrStoreRead = errors.New("the backup's files could not be read from the store")
	// ErrReadBack is returned when a volume, read back after it was filled, does not hold the backup's disk, which
	// was read whole and matched: the volume's storage did not keep what was written.
	ErrReadBack = errors.New("the volume read back does not hold what was written to it")
	// ErrOtherStore is returned when the store's mark is not the one the database knows, or there is none.
	ErrOtherStore = errors.New("the backup store is not the one this cloud's database knows")
	// ErrSpaceUnreadable is a backup whose store's free room could not be read.
	ErrSpaceUnreadable = errors.New("read the room in the store")
)

// afterWrite runs on the target after it is written and synced, before it is read back: it drops the target from
// the page cache, so that the read back comes from the storage. Tests break the target there.
var afterWrite = dropCache

// openDiskFile opens a backup's disk file. Tests make the store fail there.
var openDiskFile = func(path string) (io.ReadCloser, error) { return os.Open(path) }

// readManifestFile reads a backup's list of disks. Tests make the store fail there.
var readManifestFile = os.ReadFile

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
	// diskFileFormat names the file of each disk of a backup by its place, from 0.
	diskFileFormat = "disk-%d.img.gz"
	partial        = ".partial"
	markDir        = ".fjord-store"
	markFile       = "id"
	chunk          = 1 << 20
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
	// TargetBytes are the sizes of the volumes the restore targets are on, in their order: a target is grown to its
	// backup disk's size only within its volume. Unset, none is grown.
	TargetBytes []int64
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
		return fmt.Errorf("%w: %w", ErrSpaceUnreadable, err)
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
	return BackupDisks(ctx, []string{src}, dir, o)
}

// BackupDisks copies each disk of srcs into dir, in order, one file each, and writes backup.json last. Its progress
// runs on from one disk to the next. It does not start unless the store has room for all the disks uncompressed on top
// of the reserve, and stops when the room goes. Whatever way it fails, it leaves no file.
func BackupDisks(ctx context.Context, srcs []string, dir string, o Options) (m Manifest, err error) {
	if len(srcs) == 0 {
		return Manifest{}, errors.New("no disk to back up")
	}
	ins := make([]*os.File, 0, len(srcs))
	defer func() {
		for _, in := range ins {
			in.Close()
		}
	}()
	sizes := make([]int64, len(srcs))
	var total int64
	for i, src := range srcs {
		in, err := os.Open(src)
		if err != nil {
			return Manifest{}, err
		}
		ins = append(ins, in)
		fi, err := in.Stat()
		if err != nil {
			return Manifest{}, err
		}
		sizes[i] = fi.Size()
		total += sizes[i]
	}
	if err := o.roomFor(dir, total); err != nil {
		return Manifest{}, err
	}
	m = Manifest{Version: 1}
	defer func() {
		if err != nil {
			for _, d := range m.Disks {
				os.Remove(filepath.Join(dir, d.File))
			}
		}
	}()
	var base int64
	for i, in := range ins {
		disk := Disk{File: fmt.Sprintf(diskFileFormat, i)}
		disk.FileBytes, disk.FileSHA256, err = writeAtomically(dir, disk.File, func(out io.Writer) (err error) {
			disk.SizeBytes, disk.DiskSHA256, err = compress(ctx, in, out, sizes[i], dir, o, base)
			return err
		})
		if err != nil {
			return m, err
		}
		m.Disks = append(m.Disks, disk)
		base += sizes[i]
	}
	encoded, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return m, err
	}
	if _, _, err = writeAtomically(dir, ManifestFile, func(out io.Writer) error { _, err := out.Write(encoded); return err }); err != nil {
		return m, err
	}
	return m, nil
}

// compress reads the disk, a chunk at a time, into gzip, and returns how much it read and the SHA-256 of that. Its
// progress is reported from base on.
func compress(ctx context.Context, in io.Reader, out io.Writer, size int64, dir string, o Options, base int64) (int64, string, error) {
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
				fmt.Fprintf(o.Progress, "progress %d\n", base+done)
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
	fmt.Fprintf(o.Progress, "progress %d\n", base+done)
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
	raw, err := readManifestFile(filepath.Join(dir, ManifestFile))
	if err != nil {
		return Manifest{}, openFailure(err)
	}
	var m Manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return Manifest{}, fmt.Errorf("read %s: %w", ManifestFile, err)
	}
	if len(m.Disks) == 0 {
		return Manifest{}, fmt.Errorf("%s names no disk", ManifestFile)
	}
	for i, d := range m.Disks {
		// The file names are ours, by place: a manifest naming another file, such as one outside the folder, is not.
		if want := fmt.Sprintf(diskFileFormat, i); d.File != want {
			return Manifest{}, fmt.Errorf("%s names %q as disk %d; %s is expected", ManifestFile, d.File, i, want)
		}
	}
	return m, nil
}

// openFailure tells why a backup's file could not be opened: one that is not there is told as it is, any other error is
// the store's (ErrStoreRead).
func openFailure(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrStoreRead, err)
}

// readFailure tells why a disk file could not be read: one that is not a whole gzip stream is not the file written
// (ErrChecksum); any other error is the store's (ErrStoreRead), and the file may be whole.
func readFailure(err error) error {
	var corrupt flate.CorruptInputError
	if errors.Is(err, gzip.ErrHeader) || errors.Is(err, gzip.ErrChecksum) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) || errors.As(err, &corrupt) {
		return fmt.Errorf("%w: %v", ErrChecksum, err)
	}
	return fmt.Errorf("%w: %w", ErrStoreRead, err)
}

// expand reads a disk file of dir and gives each chunk of the disk to each, then checks the disk's size and hash.
// Its progress is reported from base on.
func expand(ctx context.Context, dir string, d Disk, o Options, base int64, each func(off int64, b []byte) error) error {
	f, err := openDiskFile(filepath.Join(dir, d.File))
	if err != nil {
		return openFailure(err)
	}
	defer f.Close()
	z, err := gzip.NewReader(f)
	if err != nil {
		return readFailure(err)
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
			return readFailure(rerr)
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

// Restore fills target, a blank disk (as CDI makes one: sparse, all zeros), from the backup in dir. It is RestoreDisks with one target.
func Restore(ctx context.Context, dir string, target string, o Options) error {
	return RestoreDisks(ctx, dir, []string{target}, o)
}

// RestoreDisks fills targets, blank disks (as CDI makes them: sparse, all zeros), from the backup in dir. It first sees
// that each volume holds its backup disk (o.TargetBytes), and reads every target whole, and writes nothing when any byte
// of any is not zero: that is a volume that may hold someone's data. Only then does it tell "blank", once, and make each
// target its backup disk's size. Chunks of zeros are not
// written, so the disks stay sparse. Then each target is synced, read back, and its SHA-256 checked. Whether they are
// fit to use is told by the error alone: on any, none is. Progress runs on through the three passes over all the disks.
func RestoreDisks(ctx context.Context, dir string, targets []string, o Options) error {
	m, err := readManifest(dir)
	if err != nil {
		return err
	}
	if len(targets) != len(m.Disks) {
		return fmt.Errorf("%d disks to fill for a backup of %d", len(targets), len(m.Disks))
	}
	if o.TargetBytes != nil && len(o.TargetBytes) != len(targets) {
		return fmt.Errorf("%d volume sizes for %d disks to fill", len(o.TargetBytes), len(targets))
	}
	outs := make([]*os.File, 0, len(targets))
	defer func() {
		for _, out := range outs {
			out.Close()
		}
	}()
	var total int64
	for i, target := range targets {
		out, err := os.OpenFile(target, os.O_RDWR, 0)
		if err != nil {
			return err
		}
		outs = append(outs, out)
		fi, err := out.Stat()
		if err != nil {
			return err
		}
		// CDI makes a blank disk smaller than its volume, and KubeVirt grows a disk toward its volume when the VM starts,
		// so the backup's disk is seldom the target's size. It is made that size below, within its volume.
		if d := m.Disks[i]; d.SizeBytes > fi.Size() {
			if o.TargetBytes == nil {
				return fmt.Errorf("%w: disk %d is %d bytes, the backup's %d, and its volume's size is not known", ErrTargetSize, i, fi.Size(), d.SizeBytes)
			}
			if d.SizeBytes > o.TargetBytes[i] {
				return fmt.Errorf("%w: disk %d of the backup is %d bytes, its volume %d", ErrTargetSize, i, d.SizeBytes, o.TargetBytes[i])
			}
		}
		total += m.Disks[i].SizeBytes
	}
	zero := make([]byte, chunk)
	var base int64
	for i, out := range outs {
		if err := readDisk(ctx, out, o, base, func(off int64, b []byte) error {
			if !bytes.Equal(b, zero[:len(b)]) {
				return fmt.Errorf("%w: a byte near offset %d of disk %d is not zero; nothing was written", ErrTargetHasData, off, i)
			}
			return nil
		}); err != nil {
			return err
		}
		base += m.Disks[i].SizeBytes
	}
	// From here on what is on the targets is ours: the line may delete them when the restore is cancelled.
	fmt.Fprintln(o.Progress, "blank")
	beforeWrite()
	for i, out := range outs {
		if err := out.Truncate(m.Disks[i].SizeBytes); err != nil {
			return fmt.Errorf("make disk %d the backup's size: %w", i, err)
		}
	}
	base = total
	for i, out := range outs {
		if err := expand(ctx, dir, m.Disks[i], o, base, func(off int64, b []byte) error {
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
		base += m.Disks[i].SizeBytes
	}
	for i, out := range outs {
		if err := afterWrite(out); err != nil {
			return err
		}
		h := sha256.New()
		if err := readDisk(ctx, out, o, base, func(_ int64, b []byte) error {
			h.Write(b)
			return nil
		}); err != nil {
			return err
		}
		if hex.EncodeToString(h.Sum(nil)) != m.Disks[i].DiskSHA256 {
			return fmt.Errorf("%w: disk %d", ErrReadBack, i)
		}
		base += m.Disks[i].SizeBytes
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

// ParseSizes reads sizes in bytes split by commas, as the line gives the volumes to fill; empty is none known.
func ParseSizes(s string) ([]int64, error) {
	if s == "" {
		return nil, nil
	}
	var sizes []int64
	for _, part := range strings.Split(s, ",") {
		n, err := strconv.ParseInt(part, 10, 64)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("size %q is not a number of bytes", part)
		}
		sizes = append(sizes, n)
	}
	return sizes, nil
}
