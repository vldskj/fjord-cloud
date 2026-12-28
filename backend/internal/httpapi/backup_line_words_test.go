package httpapi

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// clusterAddress stands for an address inside the cluster, which a project's member must not see.
const clusterAddress = "10.9.8.7"

// What the line writes down for a backup or a filling to show its owner is in its own words: the cluster's errors and
// messages, which may name its nodes and servers, go to the server's log only.
func TestLineTellsItsOwnWords(t *testing.T) {
	lt := newLineTest(t)
	halted := fakeHalted{}
	lt.line.WatchVMs(halted)
	lt.marked()
	t.Cleanup(func() { clear(unreadVMs); clear(fakeDisks) })
	clusterErr := errors.New(`Get "https://` + clusterAddress + `:10250/containerLogs/x": dial tcp ` + clusterAddress + `:10250`)
	clean := func(what, shown string) {
		t.Helper()
		if shown == "" || strings.Contains(shown, clusterAddress) {
			t.Errorf("%s shows %q", what, shown)
		}
	}

	// A backup whose copy cannot be read, past the stall time.
	b := lt.backup("w", lt.volume("w"))
	lt.round()
	lt.round()
	lt.mover.stateErr = clusterErr
	lt.later(backupStallAfter + time.Minute)
	_ = lt.line.round(lt.ctx)
	lt.mover.stateErr = nil
	clean("an unread backup", lt.status(b).StatusMessage)

	// A filling whose copy cannot be read, past the stall time, and one cancelled while it cannot be read.
	ready := lt.readyBackup("wr")
	for _, cancel := range []bool{false, true} {
		v := lt.restore(map[bool]string{false: "wr-stall", true: "wr-cancel"}[cancel], ready, kubevirt.VolumeAvailable)
		lt.round()
		lt.mover.stateErr = clusterErr
		if cancel {
			if _, err := lt.db.CancelRestore(lt.ctx, "platform", v.ID); err != nil {
				t.Fatal(err)
			}
		} else {
			lt.later(backupStallAfter + time.Minute)
		}
		_ = lt.line.round(lt.ctx)
		lt.mover.stateErr = nil
		clean("an unread filling, cancelled "+map[bool]string{false: "no", true: "yes"}[cancel], lt.volumeNow(v.ID).RestoreError)
	}

	// A filling whose blank disk failed, with the cluster's words for why.
	failed := lt.restore("wr-failed", ready, kubevirt.VolumeFailed)
	lt.states[failed.ID] = kubevirt.VolumeState{Status: kubevirt.VolumeFailed, Message: "provisioning failed on " + clusterAddress}
	lt.round()
	clean("a filling whose disk failed", lt.volumeNow(failed.ID).RestoreError)

	// A VM's backup whose VM cannot be read, past the stall time.
	vm, vb := lt.vmBackup("wv")
	unreadVMs[vm.ID] = true
	_ = lt.line.round(lt.ctx)
	lt.later(backupStallAfter + time.Minute)
	_ = lt.line.round(lt.ctx)
	if got := lt.status(vb); got.Status != domain.BackupFailed {
		t.Fatalf("an unread VM's backup %+v", got)
	}
	clean("an unread VM's backup", lt.status(vb).StatusMessage)
	delete(unreadVMs, vm.ID)

	// A VM's filling whose disk failed, with the cluster's words for why, and one whose VM cannot be read.
	vmReady := lt.readyVMBackup("wvr", halted)
	diskFailed := lt.restoreVM("wvr-failed", vmReady, halted)
	fakeDisks[diskFailed.VirtualMachine.ID+"/0"] = kubevirt.VolumeState{Status: kubevirt.VolumeFailed, Message: "provisioning failed on " + clusterAddress}
	lt.round()
	clean("a VM's filling whose disk failed", lt.vmRestore(diskFailed.VirtualMachine.ID).RestoreError)
	unread := lt.restoreVM("wvr-unread", vmReady, halted)
	lt.round()
	unreadVMs[unread.VirtualMachine.ID] = true
	lt.later(backupStallAfter + time.Minute)
	_ = lt.line.round(lt.ctx)
	if got := lt.vmRestore(unread.VirtualMachine.ID); got.RestoreState != domain.RestoreHeld {
		t.Fatalf("an unread VM's filling %+v", got)
	}
	clean("an unread VM's filling", lt.vmRestore(unread.VirtualMachine.ID).RestoreError)
	_ = storepkg.RestoreCancelled
}
