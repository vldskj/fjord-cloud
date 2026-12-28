//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestManyInsertsKeepAtMostTwoCopies swaps the ISO in a running VM's drive several times, one after the other, and
// counts the VM's copies in the cluster all along: never more than the one in the drive and the new one. Then it takes
// the ISO out and reads nothing from the API, so that only the clearing that runs in the background can take the
// last copy away.
func TestManyInsertsKeepAtMostTwoCopies(t *testing.T) {
	e := newEnv(t)
	const project = "platform"
	suffix := strconv.FormatInt(time.Now().Unix()%100000, 10)
	base := "/projects/" + project
	isoID := e.importAlpineISO(t, project, "media-many-"+suffix)
	name := "e2e-media-many-" + suffix
	id := project + "-" + name
	// The subnet is asked for first: its cleanup then runs after the VM's, which must be gone before it.
	subnet := e.someSubnet(t, project, "public")
	t.Cleanup(func() { e.deleteVM(t, project, id) })
	e.mustCall(t, http.MethodPost, base+"/vms", map[string]any{
		"name": name, "imageId": "platform-cirros", "machineTypeId": "small", "subnetId": subnet,
		"cloudInit": map[string]string{},
	}, http.StatusCreated, nil)
	e.waitRunning(t, project, id)

	// copies names the VM's ISO copies in the cluster: a DataVolume and its claim are one copy.
	copies := func() []string {
		t.Helper()
		var names []string
		for _, gvr := range []schema.GroupVersionResource{gvrDV, gvrPVC} {
			list, err := e.kube.Resource(gvr).Namespace(vmNamespace).List(context.Background(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("list %s: %v", gvr.Resource, err)
			}
			for _, item := range list.Items {
				if strings.HasPrefix(item.GetName(), id+"-cdrom-media-") && !slices.Contains(names, item.GetName()) {
					names = append(names, item.GetName())
				}
			}
		}
		slices.Sort(names)
		return names
	}
	most := 0
	count := func(when string) []string {
		t.Helper()
		names := copies()
		most = max(most, len(names))
		if len(names) > 2 {
			t.Errorf("%s: %d copies at once: %v", when, len(names), names)
		}
		return names
	}
	status := func() string {
		var resp struct {
			Data struct {
				Media *struct{ Status, Message string } `json:"media"`
			} `json:"data"`
		}
		e.call(t, http.MethodGet, base+"/vms/"+id, nil, &resp)
		if resp.Data.Media == nil {
			return "unread"
		}
		if resp.Data.Media.Status == "Failed" {
			t.Fatalf("the drive failed: %s", resp.Data.Media.Message)
		}
		return resp.Data.Media.Status
	}

	for round := 1; round <= 4; round++ {
		when := fmt.Sprintf("insert %d", round)
		// An insert waits for the copies before it to be cleared away: it is asked again until it is taken.
		eventually(t, 5*time.Minute, when+" to be taken", func() (bool, string) {
			count(when)
			code, err := e.request(http.MethodPut, base+"/vms/"+id+"/cdrom", map[string]string{"imageId": isoID}, nil)
			if code != http.StatusAccepted && code != http.StatusConflict {
				t.Fatalf("%s: %d %v", when, code, err)
			}
			return code == http.StatusAccepted, fmt.Sprint(code)
		})
		eventually(t, 10*time.Minute, when+" to be in", func() (bool, string) {
			count(when)
			s := status()
			return s == "Inserted", s
		})
	}
	t.Logf("most copies at once while swapping: %d", most)

	e.mustCall(t, http.MethodDelete, base+"/vms/"+id+"/cdrom", nil, http.StatusAccepted, nil)
	start := time.Now()
	eventually(t, 5*time.Minute, "the clearing in the background to take the last copy", func() (bool, string) {
		names := count("taken out")
		return len(names) == 0, fmt.Sprint(names)
	})
	t.Logf("the last copy went %s after the ISO was taken out, with no reads of the VM", time.Since(start).Round(time.Second))
	if s := status(); s != "Empty" {
		t.Fatalf("the drive after the ISO was taken out: %s", s)
	}
}
