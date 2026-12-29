package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// failingAttach is a cluster that takes no volume into a VM.
type failingAttach struct{ *recordingProvisioner }

func (failingAttach) AttachVolume(context.Context, string, domain.Volume) error {
	return errors.New("no")
}

// failingVM is a cluster that makes no VM.
type failingVM struct{ *recordingProvisioner }

func (failingVM) CreateVirtualMachine(context.Context, domain.VirtualMachineProvisioningPlan) error {
	return errors.New("no")
}

func named(name, want string) bool {
	return name == want || strings.HasPrefix(want, "/") && strings.HasSuffix(name, want)
}

// The log says what a member changed, by name, and nothing of what they keep secret. Members' answers go through a
// writer of their own, which must not lose any of it.
func TestAuditSaysWhatAMemberChanged(t *testing.T) {
	databases := newTestDatabases(t)
	quietLog(t)
	template, address := databases.create(t, "")
	first := newTwoProjects(t, address, nil)
	if err := first.store.ApplySchema(t.Context()); err != nil {
		t.Fatal(err)
	}
	mine := first.fill("mine", "own", "10.55.")
	theirs := first.fill("theirs", secret, secretNet)
	first.store.Close()
	if _, err := databases.conn.Exec(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1`, template); err != nil {
		t.Fatal(err)
	}
	const hidden = "hunter2-Secret"
	for name, c := range map[string]struct {
		method, path, body string
		status             int
		detail, target     string // target is the name, or how it ends when it begins with a slash
		change             func(*twoProjects)
	}{
		"a volume put on a VM":      {method: "POST", path: "/volumes/<volume>/attach", body: `{"vmId":"<vm>"}`, status: 204, detail: "vm:own-vm"},
		"on a VM of another":        {method: "POST", path: "/volumes/<volume>/attach", body: `{"vmId":"<theirVM>"}`, status: 404},
		"a volume taken off":        {method: "POST", path: "/volumes/<usedVolume>/detach", status: 204, detail: "vm:own-usedvm"},
		"a new volume on a VM":      {method: "POST", path: "/volumes", body: `{"name":"new","sizeGiB":1,"vmId":"<vm>"}`, status: 201, detail: "vm:own-vm", target: "new"},
		"a new volume":              {method: "POST", path: "/volumes", body: `{"name":"new","sizeGiB":1}`, status: 201, target: "new"},
		"a new volume not attached": {method: "POST", path: "/volumes", body: `{"name":"new","sizeGiB":1,"vmId":"<vm>"}`, status: 502, detail: "vm:own-vm", target: "new", change: func(w *twoProjects) { w.deps.Provisioner = failingAttach{w.vms} }},
		"volumes with their VM": {method: "DELETE", path: "/vms/<usedVM>?volumes=<usedVolume>", status: 204, detail: "volumes:own-usedvolume", change: func(w *twoProjects) {
			w.sql(`UPDATE volumes SET reverting_to = NULL`)
			w.sql(`UPDATE virtual_machines SET reverting_to = NULL`)
		}},
		"a larger volume":        {method: "POST", path: "/volumes/<volume>/grow", body: `{"sizeGiB":7}`, status: 202, detail: "sizeGiB:7"},
		"a volume of a snapshot": {method: "POST", path: "/volumes", body: `{"name":"new","snapshotId":"<snapshot>","vmId":"<vm>"}`, status: 201, detail: "vm:own-vm snapshot:own-snapshot", target: "new"},
		"a volume put back":      {method: "POST", path: "/volumes/<volume>/revert", body: `{"snapshotId":"<snapshot>"}`, status: 202, detail: "snapshot:own-snapshot"},
		"a VM put back":          {method: "POST", path: "/vms/<vm>/revert", body: `{"snapshotId":"<rootSnapshot>"}`, status: 202, detail: "snapshot:own-rootsnapshot"},
		"with one of another":    {method: "POST", path: "/volumes/<volume>/revert", body: `{"snapshotId":"<theirSnapshot>"}`, status: 404},
		"a volume too large":     {method: "POST", path: "/volumes/<volume>/grow", body: `{"sizeGiB":99999999}`, status: 400},
		"a larger root disk":     {method: "POST", path: "/vms/<vm>/grow-root-disk", body: `{"sizeGiB":700}`, status: 202, detail: "sizeGiB:700"},
		"an ISO":                 {method: "PUT", path: "/vms/<vm>/cdrom", body: `{"imageId":"<iso>"}`, status: 202, detail: "iso:own-iso"},
		"an ISO of another":      {method: "PUT", path: "/vms/<vm>/cdrom", body: `{"imageId":"<theirISO>"}`, status: 404},
		"listeners": {method: "PUT", path: "/load-balancers/<loadBalancer>/listeners", status: 200, detail: "ports:81>80,443>8443 targets:own-vm,own-container",
			body: `{"listeners":[{"port":81,"targetPort":80,"vmIds":["<vm>"],"containerIds":["<container>"]},{"port":443,"targetPort":8443,"vmIds":["<vm>"]}]}`},
		"a load balancer":          {method: "POST", path: "/load-balancers", body: `{"name":"new","subnetId":"<subnet>",` + newListener + `}`, status: 201, detail: "ports:81>80 targets:own-vm,own-container", target: "new"},
		"a backup of a volume":     {method: "POST", path: "/backups", body: `{"name":"new","volumeId":"<volume>"}`, status: 201, detail: "volumes:own-volume", target: "new"},
		"a backup of a VM":         {method: "POST", path: "/backups", body: `{"name":"new","vmId":"<vm>"}`, status: 201, detail: "vm:own-vm", target: "new"},
		"a backup of another's VM": {method: "POST", path: "/backups", body: `{"name":"new","vmId":"<theirVM>"}`, status: 404},
		"a volume from a backup":   {method: "POST", path: "/backups/<backup>/volumes", body: `{"name":"new"}`, status: 201, target: "/new"},
		"a VM from a backup":       {method: "POST", path: "/backups/<vmBackup>/vms", body: `{"name":"new","subnetId":"<subnet>"}`, status: 201, target: "/new"},
		"a VM left unmade":         {method: "POST", path: "/backups/<vmBackup>/vms", body: `{"name":"new","subnetId":"<subnet>"}`, status: 502, detail: "vm:new", change: func(w *twoProjects) { w.deps.Provisioner = failingVM{w.vms} }},
		"a backup deleted":         {method: "DELETE", path: "/backups/<freeBackup>", status: 202},
		"a restore stopped":        {method: "POST", path: "/volumes/<restoringVolume>/restore/cancel", status: 204},
		"a held volume kept":       {method: "POST", path: "/volumes/<heldVolume>/restore/accept", status: 200},
		"a VM with a password": {method: "POST", path: "/vms", status: 201, target: "new",
			body: newVM + `"imageId":"<image>","cloudInit":{"username":"ops","password":"` + hidden + `"}}`},
		"a container with a secret": {method: "POST", path: "/containers", status: 201, target: "new",
			body: `{"name":"new","image":"nginx:1.27","cpuMillis":500,"memoryBytes":536870912,"subnetId":"<subnet>","env":[{"name":"TOKEN","value":"` + hidden + `"}]}`},
	} {
		t.Run(name, func(t *testing.T) {
			_, address := databases.create(t, template)
			w := newTwoProjects(t, address, first)
			defer w.store.Close()
			if c.change != nil {
				c.change(w)
				w.router = NewRouterWithDependencies(w.deps)
			}
			ids := things{"theirSnapshot": theirs["snapshot"], "theirVM": theirs["vm"], "theirISO": theirs["iso"]}
			for kind, id := range mine {
				ids[kind] = id
			}
			path, body, _ := projectCall{path: c.path, body: c.body}.with(ids, nil, nil)
			a, audit := newAuditTest(t, w.router)
			answer := a.send("member", c.method, "/api/v1/projects/mine"+path, body)
			if answer.Code != c.status {
				t.Fatalf("%d %s", answer.Code, answer.Body)
			}
			got := audit.take()
			if len(got) != 1 || got[0].Detail != c.detail || !named(got[0].TargetName, c.target) || got[0].TargetID == "" && c.status != http.StatusNotFound || got[0].Status != c.status {
				t.Errorf("%+v, want %q of %q", got, c.detail, c.target)
			}
			if text, _ := json.Marshal(got); strings.Contains(string(text), hidden) || strings.Contains(string(text), secret) && c.status != http.StatusNotFound {
				t.Errorf("the log tells too much: %s", text)
			}
		})
	}
}

// A name in a detail stays in one piece on the screen, which takes details apart at spaces.
func TestAuditDetailOfNamesWithSpaces(t *testing.T) {
	w := &auditedWriter{}
	auditDetail(&memberWriter{ResponseWriter: w}, "iso:"+detailName(" Ubuntu 26.04\nserver"), "sizeGiB:1")
	if w.detail != "iso:Ubuntu\u00a026.04server sizeGiB:1" {
		t.Errorf("%q", w.detail)
	}
	w = &auditedWriter{}
	auditDetail(w, "targets:"+strings.Repeat("가", 2000))
	if n := len([]rune(w.detail)); n != auditMaxDetail || !strings.HasSuffix(w.detail, "…") {
		t.Errorf("%d characters", n)
	}
}
