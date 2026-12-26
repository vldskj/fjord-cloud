//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var (
	gvrPVC      = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	gvrKubeVirt = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "kubevirts"}
)

// alpineISO is a small public Linux install ISO (66,060,288 bytes); commercial OS ISOs are never used in tests.
const alpineISO = "https://dl-cdn.alpinelinux.org/alpine/v3.21/releases/x86_64/alpine-virt-3.21.3-x86_64.iso"

// claimsNamed names the claims in the VM namespace whose name starts with prefix.
func (e *env) claimsNamed(t *testing.T, prefix string) []string {
	t.Helper()
	list, err := e.kube.Resource(gvrPVC).Namespace(vmNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list claims: %v", err)
	}
	var names []string
	for _, item := range list.Items {
		if strings.HasPrefix(item.GetName(), prefix) {
			names = append(names, item.GetName())
		}
	}
	return names
}

// TestISOInstallWithUEFIState installs from the Alpine ISO as a Windows VM, so it boots with UEFI, Secure Boot
// and a TPM: KubeVirt keeps their state in a volume of the VM. Deleting the VM takes that volume and the CD-ROMs
// with it. It needs KubeVirt's vmStateStorageClass. Windows itself is not installed here (not verified).
func TestISOInstallWithUEFIState(t *testing.T) {
	e := newEnv(t)
	const project = "platform"
	suffix := fmt.Sprintf("%d", time.Now().Unix()%100000)

	kv, err := e.get(t, gvrKubeVirt, "kubevirt", "kubevirt")
	if err != nil {
		t.Fatalf("read KubeVirt: %v", err)
	}
	if class, _, _ := unstructured.NestedString(kv.Object, "spec", "configuration", "vmStateStorageClass"); class == "" {
		t.Fatal("KubeVirt has no vmStateStorageClass; set it with KUBEVIRT_VM_STATE_STORAGE_CLASS=kvirt ./scripts/install-kubevirt.sh")
	}

	isoID := e.importAlpineISO(t, project, suffix)

	var vm struct {
		Data struct {
			ID                 string `json:"id"`
			Firmware           string `json:"firmware"`
			InstallISOAttached bool   `json:"installIsoAttached"`
		} `json:"data"`
	}
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": "uefi-" + suffix, "machineTypeId": "small", "subnetId": e.someSubnet(t, project, "private"), "boot": map[string]string{"iso": isoID, "osType": "windows"},
	}, http.StatusCreated, &vm)
	vmID := vm.Data.ID
	deleted := false
	t.Cleanup(func() {
		if !deleted {
			e.deleteGuestThatHoldsOut(t, project, vmID)
		}
	})
	if vm.Data.Firmware != "efi" || !vm.Data.InstallISOAttached {
		t.Fatalf("vm %+v", vm.Data)
	}
	e.waitRunning(t, project, vmID)

	statePrefix := "persistent-state-for-" + vmID + "-"
	eventually(t, 2*time.Minute, "the UEFI state volume", func() (bool, string) {
		names := e.claimsNamed(t, statePrefix)
		return len(names) == 1, fmt.Sprint(names)
	})
	if _, err := e.get(t, gvrDV, vmNamespace, vmID+"-cdrom-0"); err != nil {
		t.Fatalf("install ISO CD-ROM: %v", err)
	}

	e.deleteGuestThatHoldsOut(t, project, vmID)
	deleted = true
	eventually(t, 3*time.Minute, "the VM's state volume and CD-ROM to go", func() (bool, string) {
		left := append(e.claimsNamed(t, statePrefix), e.claimsNamed(t, vmID+"-cdrom-")...)
		return len(left) == 0, fmt.Sprint(left)
	})
}

// endLauncher deletes the pod a VM runs in without waiting for its guest to shut down.
func (e *env) endLauncher(t *testing.T, vmID string) {
	t.Helper()
	pods := e.kube.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace(vmNamespace)
	list, err := pods.List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list pods: %v", err)
	}
	zero := int64(0)
	for _, pod := range list.Items {
		if strings.HasPrefix(pod.GetName(), "virt-launcher-"+vmID+"-") {
			if err := pods.Delete(context.Background(), pod.GetName(), metav1.DeleteOptions{GracePeriodSeconds: &zero}); err != nil && !apierrors.IsNotFound(err) {
				t.Fatalf("end %s: %v", pod.GetName(), err)
			}
		}
	}
}

// importAlpineISO registers the Alpine ISO as an image of project and waits until VMs can boot from it. The image
// is deleted when the test ends.
func (e *env) importAlpineISO(t *testing.T, project, suffix string) string {
	t.Helper()
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/images", map[string]string{
		"name": "e2e-alpine-" + suffix, "osType": "linux", "sourceUrl": alpineISO, "format": "iso",
	}, http.StatusCreated, &created)
	isoID := created.Data.ID
	t.Cleanup(func() { e.deleteUntilGone(t, "/projects/"+project+"/images/"+isoID) })
	eventually(t, 10*time.Minute, "the ISO to be imported", func() (bool, string) {
		var resp struct {
			Data []struct {
				ID, Status, CacheStatus, StatusMessage string
			} `json:"data"`
		}
		e.mustCall(t, http.MethodGet, "/projects/"+project+"/images", nil, http.StatusOK, &resp)
		for _, img := range resp.Data {
			if img.ID == isoID {
				if img.Status == "Failed" {
					t.Fatalf("ISO import failed: %s", img.StatusMessage)
				}
				return img.Status == "Ready" && img.CacheStatus == "Ready", img.Status + "/" + img.CacheStatus
			}
		}
		return false, "image not listed"
	})
	return isoID
}

// TestForceStopEndsAGuestThatDoesNotShutDown boots the Alpine ISO as a Windows VM, which KubeVirt gives an hour to
// shut down, and whose installer does not answer the ACPI power button: a stop leaves it running, and a force stop
// ends it at once.
func TestForceStopEndsAGuestThatDoesNotShutDown(t *testing.T) {
	e := newEnv(t)
	const project = "platform"
	suffix := fmt.Sprintf("%d", time.Now().Unix()%100000)
	isoID := e.importAlpineISO(t, project, suffix)
	network := project + "-force-" + suffix
	t.Cleanup(func() { e.deleteNetwork(t, "/projects/"+project+"/networks/"+network) })
	t.Cleanup(func() { e.deleteSubnets(t, "/projects/"+project+"/networks/"+network+"/subnets") })
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/networks", map[string]any{
		"name": "force-" + suffix, "cidr": "10.236.0.0/16",
		"subnets": []map[string]string{{"name": "a", "cidr": "10.236.1.0/24", "type": "private"}},
	}, http.StatusCreated, nil)

	var vm struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms", map[string]any{
		"name": "force-" + suffix, "machineTypeId": "small", "subnetId": network + "-a",
		"boot": map[string]string{"iso": isoID, "osType": "windows"},
	}, http.StatusCreated, &vm)
	vmID := vm.Data.ID
	t.Cleanup(func() { e.deleteGuestThatHoldsOut(t, project, vmID) })
	e.waitRunning(t, project, vmID)
	// Let the installer boot past the firmware, which would answer the power button itself.
	time.Sleep(45 * time.Second)

	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+vmID+"/stop", nil, http.StatusAccepted, nil)
	time.Sleep(45 * time.Second)
	if _, err := e.get(t, gvrVMI, vmNamespace, vmID); err != nil {
		t.Fatalf("expected the guest to ignore the stop and run on, got %v", err)
	}

	asked := time.Now()
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+vmID+"/force-stop", nil, http.StatusAccepted, nil)
	eventually(t, 2*time.Minute, "the instance to end after a force stop", func() (bool, string) {
		_, err := e.get(t, gvrVMI, vmNamespace, vmID)
		if apierrors.IsNotFound(err) {
			return true, ""
		}
		return false, fmt.Sprintf("still there (%v)", err)
	})
	t.Logf("the instance ended %s after the force stop", time.Since(asked).Round(time.Second))
	// A second force stop of a VM already off is not an error.
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+vmID+"/force-stop", nil, http.StatusAccepted, nil)

	// Deleted while it runs, the VM stays as Deleting for as long as the guest holds out, and can be forced off.
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+vmID+"/start", nil, http.StatusAccepted, nil)
	e.waitRunning(t, project, vmID)
	time.Sleep(45 * time.Second)
	e.mustCall(t, http.MethodDelete, "/projects/"+project+"/vms/"+vmID, nil, http.StatusAccepted, nil)
	time.Sleep(30 * time.Second)
	var detail struct {
		Data struct {
			RuntimeStatus string `json:"runtimeStatus"`
		} `json:"data"`
	}
	e.mustCall(t, http.MethodGet, "/projects/"+project+"/vms/"+vmID, nil, http.StatusOK, &detail)
	if detail.Data.RuntimeStatus != "Deleting" {
		t.Fatalf("expected Deleting while the guest holds out, got %q", detail.Data.RuntimeStatus)
	}
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+vmID+"/start", nil, http.StatusConflict, nil)
	asked = time.Now()
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+vmID+"/force-stop", nil, http.StatusAccepted, nil)
	eventually(t, 2*time.Minute, "the deleted VM to go after a force stop", func() (bool, string) {
		status, err := e.request(http.MethodGet, "/projects/"+project+"/vms/"+vmID, nil, nil)
		return status == http.StatusNotFound, fmt.Sprintf("%d %v", status, err)
	})
	t.Logf("the deleted VM went %s after the force stop", time.Since(asked).Round(time.Second))
}

// deleteGuestThatHoldsOut deletes a VM whose guest does not answer the power button. A Windows VM gets an hour to
// shut down, and stays Deleting for it, so it is forced off first; the launcher pod is ended if even that fails.
func (e *env) deleteGuestThatHoldsOut(t *testing.T, project, vmID string) {
	t.Helper()
	path := "/projects/" + project + "/vms/" + vmID
	if status := e.call(t, http.MethodDelete, path, nil, nil); status != http.StatusNotFound {
		e.call(t, http.MethodPost, path+"/force-stop", nil, nil)
	}
	if !e.deleteUntilGone(t, path) {
		e.endLauncher(t, vmID)
		e.deleteUntilGone(t, path)
	}
}
