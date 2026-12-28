package httpapi

import (
	"fmt"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// What the mover says of disk 10 names disk 10 only, not disk 1 as well.
func TestNamedDisksNamesTheDiskSaid(t *testing.T) {
	cur := storepkg.LineWork{Kind: storepkg.BackupWorkRestoreVM}
	for i := range 11 {
		cur.Volumes = append(cur.Volumes, domain.Volume{Name: fmt.Sprintf("v%d", i+1)})
	}
	if got, want := namedDisks("disk 10 differs from its backup", cur), "disk 10 differs from its backup (volume v10 (disk 10))"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := namedDisks("disk 1: no space", cur), "disk 1: no space (volume v1 (disk 1))"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
