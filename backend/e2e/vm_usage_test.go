//go:build e2e

package e2e

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

type usagePoint struct {
	At          time.Time `json:"at"`
	State       string    `json:"state"`
	CPUPercent  *float64  `json:"cpuPercent"`
	MemoryBytes *float64  `json:"memoryBytes"`
	DiskWritten *float64  `json:"diskWritten"`
	NetReceived *float64  `json:"netReceived"`
}

func told(value *float64) string {
	if value == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f", *value)
}

func (e *env) lastUsage(t *testing.T, project, id string) (last usagePoint, found bool) {
	t.Helper()
	var resp struct {
		Data struct {
			Points []usagePoint `json:"points"`
		} `json:"data"`
	}
	e.mustCall(t, http.MethodGet, "/projects/"+project+"/vms/"+id+"/usage?range=1h", nil, http.StatusOK, &resp)
	if len(resp.Data.Points) == 0 {
		return last, false
	}
	return resp.Data.Points[len(resp.Data.Points)-1], true
}

// TestVMUsage uses the CPU of one CirrOS VM, finds that in its usage, and stops it: it is off then, not at 0. Whether
// the guest tells its memory depends on its image and is only logged.
func TestVMUsage(t *testing.T) {
	e := newEnv(t)
	const project = "data"
	id := e.createVM(t, project, fmt.Sprintf("e2e-usage-%d", time.Now().Unix()%100000), e.someSubnet(t, project, "public"))
	e.waitRunning(t, project, id)
	c := e.openConsole(t, project, id)
	c.login()
	// It ends by itself, whatever becomes of this test.
	if code, out := c.run("{ (end=$(( $(date +%s) + 420 )); while [ $(date +%s) -lt $end ]; do :; done) >/dev/null 2>&1 & }", 20*time.Second); code != 0 {
		t.Fatalf("start using the cpu: %d %s", code, out)
	}
	eventually(t, 7*time.Minute, "the cpu in the usage", func() (bool, string) {
		p, ok := e.lastUsage(t, project, id)
		state := fmt.Sprintf("%s %s: cpu %s%%, memory %s, written %s/s, received %s/s", p.At.Format("15:04"), p.State, told(p.CPUPercent), told(p.MemoryBytes), told(p.DiskWritten), told(p.NetReceived))
		if ok && p.CPUPercent != nil && *p.CPUPercent > 30 {
			t.Log(state)
			return true, state
		}
		return false, state
	})
	e.mustCall(t, http.MethodPost, "/projects/"+project+"/vms/"+id+"/stop", nil, http.StatusAccepted, nil)
	eventually(t, 8*time.Minute, "off in the usage", func() (bool, string) {
		p, _ := e.lastUsage(t, project, id)
		if p.State != "ok" && (p.CPUPercent != nil || p.MemoryBytes != nil) {
			t.Errorf("%s has values: %+v", p.State, p)
		}
		return p.State == "off", p.State
	})
}
