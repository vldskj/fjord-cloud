// fjord-mover copies one disk between a volume and the backup store, in a pod of its own that the API starts and
// watches. It writes "progress <bytes>" lines while it works, and as its last line "result <json>" when it succeeds.
// A check writes a "present <project>/<backup>" line for each backup before its result, which counts them. It exits 1
// with the reason on its last line, "error <why>", otherwise; before that, "refused has-data" when the volume to fill
// holds data and "refused other-store" when the store is not the one the database knows, as then nothing was touched.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/vldskj/fjord-cloud/backend/internal/mover"
)

func main() {
	if len(os.Args) < 2 {
		fail(fmt.Errorf("usage: fjord-mover backup|restore|delete|check [flags]"))
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	src := fs.String("source", "/source/disk.img", "the disks to back up, in order, split by commas")
	store := fs.String("store", "/store", "the backup's folder in the store, or for check the store itself")
	target := fs.String("target", "/target/disk.img", "the blank disks to fill, in the backup's order, split by commas")
	targetBytes := fs.String("target-bytes", "", "restore: the sizes of the volumes the disks are on, split by commas")
	reserve := fs.Int64("reserve-percent", 20, "percent of the store to keep free")
	readMiBps := fs.Int64("read-mibps", 40, "MiB read each second at most; 0 is no limit")
	mark := fs.Bool("mark", false, "check: write a mark when the store has none")
	markDir := fs.String("mark-dir", "/mark", "backup, restore, delete: the store's mark folder")
	storeID := fs.String("store-id", "", "backup, restore, delete: the mark the store must carry")
	_ = fs.Parse(os.Args[2:])
	o := mover.Options{Space: mover.Statfs, ReservePercent: *reserve, ReadBytesPerSecond: *readMiBps << 20, Progress: os.Stdout}
	if os.Args[1] != "check" {
		if err := mover.CheckMark(*markDir, *storeID); err != nil {
			fail(err)
		}
	}
	var result any = struct{}{}
	var err error
	switch os.Args[1] {
	case "backup":
		result, err = mover.BackupDisks(ctx, strings.Split(*src, ","), *store, o)
	case "restore":
		if o.TargetBytes, err = mover.ParseSizes(*targetBytes); err == nil {
			err = mover.RestoreDisks(ctx, *store, strings.Split(*target, ","), o)
		}
	case "delete":
		err = mover.Delete(*store)
	case "check":
		var r mover.CheckResult
		if r, err = mover.Check(*store, *mark, mover.Statfs); err == nil {
			if err = r.WriteLines(os.Stdout); err == nil {
				return
			}
		}
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fail(err)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		fail(err)
	}
	fmt.Printf("result %s\n", encoded)
}

func fail(err error) {
	switch {
	case errors.Is(err, mover.ErrTargetHasData):
		fmt.Println("refused has-data")
	case errors.Is(err, mover.ErrOtherStore):
		fmt.Println("refused other-store")
	}
	fmt.Printf("error %s\n", err)
	os.Exit(1)
}
