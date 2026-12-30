package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// projectCall is a request that a member of the project "mine" may make. <kind> stands for the ID of a thing: of an own
// one the request works, of one in another project it must be answered as if there were no such thing.
type projectCall struct {
	path, body string
	own        int // the answer with own things; 0 is any success
}

const (
	newListener = `"listeners":[{"port":81,"targetPort":80,"vmIds":["<vm>"],"containerIds":["<container>"]}]`
	newVM       = `{"name":"new","machineTypeId":"medium","subnetId":"<subnet>",`
)

// projectCalls has every route of a project, and every field of a body that names a thing.
var projectCalls = map[string][]projectCall{
	"GET /containers":                              {{path: "/containers"}, {path: "/containers?networkId=<network>"}},
	"POST /containers":                             {{path: "/containers", body: `{"name":"new","image":"nginx:1.27","cpuMillis":500,"memoryBytes":536870912,"subnetId":"<subnet>","securityGroupIds":["<group>"]}`}},
	"GET /containers/{containerID}":                {{path: "/containers/<container>"}},
	"DELETE /containers/{containerID}":             {{path: "/containers/<container>"}},
	"GET /containers/{containerID}/console/stream": {{path: "/containers/<container>/console/stream"}},
	"PUT /containers/{containerID}/image":          {{path: "/containers/<container>/image", body: `{"image":"nginx:1.28"}`}},
	"GET /containers/{containerID}/logs":           {{path: "/containers/<container>/logs"}},
	"POST /containers/{containerID}/restart":       {{path: "/containers/<container>/restart"}},
	"PUT /containers/{containerID}/security-groups": {
		{path: "/containers/<container>/security-groups", body: `{"securityGroupIds":["<freeGroup>"]}`}},
	"POST /containers/{containerID}/start": {{path: "/containers/<container>/start"}},
	"POST /containers/{containerID}/stop":  {{path: "/containers/<container>/stop"}},

	"GET /floating-ips":                   {{path: "/floating-ips"}},
	"POST /floating-ips":                  {{path: "/floating-ips"}},
	"DELETE /floating-ips/{floatingIPID}": {{path: "/floating-ips/<floatingIP>"}},
	"PUT /floating-ips/{floatingIPID}/target": {
		{path: "/floating-ips/<floatingIP>/target", body: `{"type":"vm","id":"<vm>"}`},
		{path: "/floating-ips/<floatingIP>/target", body: `{"type":"load_balancer","id":"<loadBalancer>"}`},
		{path: "/floating-ips/<floatingIP>/target", body: `{"type":"container","id":"<container>"}`}},
	"DELETE /floating-ips/{floatingIPID}/target": {{path: "/floating-ips/<usedFloatingIP>/target"}},

	"GET /images": {{path: "/images"}},
	"POST /images": {
		{path: "/images", body: `{"name":"new","source":"snapshot","snapshotId":"<rootSnapshot>"}`},
		{path: "/images", body: `{"name":"new","source":"vm","vmId":"<vm>"}`}},
	"DELETE /images/{imageID}":     {{path: "/images/<image>"}},
	"PUT /images/{imageID}/upload": {{path: "/images/<image>/upload", own: http.StatusConflict}},

	"GET /kubernetes-clusters":                          {{path: "/kubernetes-clusters"}},
	"POST /kubernetes-clusters":                         {{path: "/kubernetes-clusters", body: `{"name":"new","version":"v1.36.0","subnetId":"<subnet>","machineTypeId":"large","workerCount":0}`}},
	"GET /kubernetes-clusters/{clusterID}":              {{path: "/kubernetes-clusters/<cluster>"}},
	"DELETE /kubernetes-clusters/{clusterID}":           {{path: "/kubernetes-clusters/<cluster>"}},
	"GET /kubernetes-clusters/{clusterID}/kubeconfig":   {{path: "/kubernetes-clusters/<cluster>/kubeconfig"}},
	"PUT /kubernetes-clusters/{clusterID}/version":      {{path: "/kubernetes-clusters/<cluster>/version", body: `{"version":"v1.37.0"}`}},
	"PUT /kubernetes-clusters/{clusterID}/worker-count": {{path: "/kubernetes-clusters/<cluster>/worker-count", body: `{"workerCount":1}`}},

	"GET /load-balancers":                             {{path: "/load-balancers"}, {path: "/load-balancers?networkId=<network>"}},
	"POST /load-balancers":                            {{path: "/load-balancers", body: `{"name":"new","subnetId":"<subnet>",` + newListener + `}`}},
	"GET /load-balancers/{loadBalancerID}":            {{path: "/load-balancers/<loadBalancer>"}},
	"DELETE /load-balancers/{loadBalancerID}":         {{path: "/load-balancers/<loadBalancer>"}},
	"PUT /load-balancers/{loadBalancerID}/listeners":  {{path: "/load-balancers/<loadBalancer>/listeners", body: `{` + newListener + `}`}},
	"GET /networks":                                   {{path: "/networks"}},
	"POST /networks":                                  {{path: "/networks", body: `{"name":"new","cidr":"10.77.0.0/16"}`}},
	"DELETE /networks/{networkID}":                    {{path: "/networks/<freeNetwork>"}},
	"POST /networks/{networkID}/subnets":              {{path: "/networks/<freeNetwork>/subnets", body: `{"name":"new","cidr":"<freeCIDR>","type":"private"}`}},
	"GET /networks/{networkID}/subnets":               {{path: "/networks/<network>/subnets"}},
	"DELETE /networks/{networkID}/subnets/{subnetID}": {{path: "/networks/<network>/subnets/<freeSubnet>"}},

	"GET /security-groups":              {{path: "/security-groups"}, {path: "/security-groups?networkId=<network>"}},
	"POST /security-groups":             {{path: "/security-groups", body: `{"name":"new","networkId":"<network>"}`}},
	"GET /security-groups/{groupID}":    {{path: "/security-groups/<group>"}},
	"DELETE /security-groups/{groupID}": {{path: "/security-groups/<freeGroup>"}},
	"POST /security-groups/{groupID}/rules": {
		{path: "/security-groups/<group>/rules", body: `{"rules":[{"direction":"inbound","protocol":"all","remoteGroupId":"<freeGroup>"}]}`}},
	"POST /security-groups/{groupID}/rules/delete":     {{path: "/security-groups/<group>/rules/delete", body: `{"ruleIds":["<rule>"]}`}},
	"DELETE /security-groups/{groupID}/rules/{ruleID}": {{path: "/security-groups/<group>/rules/<rule>"}},

	"GET /snapshots": {{path: "/snapshots"}},
	"POST /snapshots": {
		{path: "/snapshots", body: `{"name":"new","volumeId":"<volume>"}`},
		{path: "/snapshots", body: `{"name":"new","vmId":"<vm>"}`}},
	"GET /snapshots/{snapshotID}": {{path: "/snapshots/<snapshot>"}, {path: "/snapshots/<rootSnapshot>"}},
	"DELETE /snapshots/{snapshotID}": {
		{path: "/snapshots/<snapshot>"},
		{path: "/snapshots/<rootSnapshot>"},
		// Something is being made from these.
		{path: "/snapshots/<volumeRevertSnapshot>", own: http.StatusConflict},
		{path: "/snapshots/<vmRevertSnapshot>", own: http.StatusConflict},
		{path: "/snapshots/<imageSnapshot>", own: http.StatusConflict},
		{path: "/snapshots/<copiedSnapshot>", own: http.StatusConflict}},

	"GET /usage": {{path: "/usage"}},

	"GET /vms": {{path: "/vms"}},
	"POST /vms": {
		{path: "/vms", body: newVM + `"imageId":"<image>","securityGroupIds":["<group>"]}`},
		{path: "/vms", body: newVM + `"boot":{"iso":"<iso>","driverIso":"<driverISO>","osType":"windows"}}`}},
	"GET /vms/{vmID}":                         {{path: "/vms/<vm>"}},
	"DELETE /vms/{vmID}":                      {{path: "/vms/<vm>"}, {path: "/vms/<isoVM>?volumes=<isoVolume>"}},
	"DELETE /vms/{vmID}/cdroms/{index}":       {{path: "/vms/<isoVM>/cdroms/0"}},
	"PUT /vms/{vmID}/cdrom":                   {{path: "/vms/<vm>/cdrom", body: `{"imageId":"<iso>"}`}},
	"DELETE /vms/{vmID}/cdrom":                {{path: "/vms/<vm>/cdrom"}},
	"GET /vms/{vmID}/console":                 {{path: "/vms/<vm>/console"}},
	"GET /vms/{vmID}/console/log":             {{path: "/vms/<vm>/console/log"}},
	"GET /vms/{vmID}/usage":                   {{path: "/vms/<vm>/usage?range=1h"}, {path: "/vms/<vm>/usage?range=24h"}},
	"GET /vms/{vmID}/console/stream":          {{path: "/vms/<vm>/console/stream"}},
	"POST /vms/{vmID}/force-stop":             {{path: "/vms/<vm>/force-stop"}},
	"POST /vms/{vmID}/restart":                {{path: "/vms/<vm>/restart"}},
	"POST /vms/{vmID}/revert":                 {{path: "/vms/<vm>/revert", body: `{"snapshotId":"<rootSnapshot>"}`}},
	"DELETE /vms/{vmID}/revert":               {{path: "/vms/<vm>/revert", own: http.StatusConflict}},
	"PUT /vms/{vmID}/security-groups":         {{path: "/vms/<vm>/security-groups", body: `{"securityGroupIds":["<freeGroup>"]}`}},
	"POST /vms/{vmID}/start":                  {{path: "/vms/<vm>/start"}},
	"POST /vms/{vmID}/stop":                   {{path: "/vms/<vm>/stop"}},
	"GET /vms/{vmID}/vnc":                     {{path: "/vms/<vm>/vnc"}},
	"GET /volumes":                            {{path: "/volumes"}},
	"GET /volumes/{volumeID}":                 {{path: "/volumes/<volume>"}},
	"DELETE /volumes/{volumeID}":              {{path: "/volumes/<volume>"}},
	"POST /volumes/{volumeID}/attach":         {{path: "/volumes/<volume>/attach", body: `{"vmId":"<vm>"}`}},
	"POST /volumes/{volumeID}/detach":         {{path: "/volumes/<usedVolume>/detach"}},
	"POST /volumes/{volumeID}/revert":         {{path: "/volumes/<volume>/revert", body: `{"snapshotId":"<snapshot>"}`}},
	"DELETE /volumes/{volumeID}/revert":       {{path: "/volumes/<volume>/revert", own: http.StatusConflict}},
	"GET /volumes/{volumeID}/backup-estimate": {{path: "/volumes/<volume>/backup-estimate"}},
	"POST /volumes/{volumeID}/restore/accept": {{path: "/volumes/<heldVolume>/restore/accept"}},
	"POST /volumes/{volumeID}/restore/cancel": {{path: "/volumes/<restoringVolume>/restore/cancel"}},
	"GET /backups":                            {{path: "/backups"}},
	"POST /backups":                           {{path: "/backups", body: `{"name":"new","volumeId":"<volume>"}`}, {path: "/backups", body: `{"name":"new","vmId":"<vm>"}`}},
	"GET /backups/{backupID}":                 {{path: "/backups/<backup>"}},
	"DELETE /backups/{backupID}":              {{path: "/backups/<freeBackup>"}},
	"POST /backups/{backupID}/volumes":        {{path: "/backups/<backup>/volumes", body: `{"name":"new"}`}},
	"POST /backups/{backupID}/vms":            {{path: "/backups/<vmBackup>/vms", body: `{"name":"new","subnetId":"<subnet>","securityGroupIds":["<group>"]}`}},
	"GET /vms/{vmID}/backup-estimate":         {{path: "/vms/<vm>/backup-estimate"}},
	"POST /vms/{vmID}/restore/cancel":         {{path: "/vms/<vm>/restore/cancel", own: http.StatusConflict}},
	"POST /vms/{vmID}/restore/accept":         {{path: "/vms/<vm>/restore/accept", own: http.StatusConflict}},
	"POST /vms/{vmID}/grow-root-disk":         {{path: "/vms/<vm>/grow-root-disk", body: `{"sizeGiB":900}`}},
	"POST /volumes/{volumeID}/grow":           {{path: "/volumes/<volume>/grow", body: `{"sizeGiB":900}`}},
	"POST /volumes": {
		{path: "/volumes", body: `{"name":"new","sizeGiB":1,"vmId":"<vm>"}`},
		{path: "/volumes", body: `{"name":"new","snapshotId":"<snapshot>"}`}},
}

// things has IDs by kind.
type things map[string]string

var kindToken = regexp.MustCompile(`<(\w+)>`)

// secret is in the name of everything of the other project, and secretNet begins its addresses.
const (
	secret    = "veiled"
	secretNet = "10.66."
)

// twoProjects is the API on a real database in which the projects "mine" and "theirs" have one of everything.
type twoProjects struct {
	t        *testing.T
	database string
	store    *storepkg.Postgres
	router   http.Handler
	vms      *recordingProvisioner
	networks *recordingNetworkProvisioner
	pods     *fakeContainerCluster
	k8s      *fakeKubernetes
	cache    *recordingImageCache
	console  *recordingConsoleStreamer
	reader   *lbReader
	halted   *fakeSnapshotReader
	volumes  fakeVolumeStates
	deps     Dependencies
	follows  []*ContainerSync // of each router made, stopped by close
}

// route makes the router again from deps.
func (w *twoProjects) route() {
	var containers *ContainerSync
	w.router, _, _, containers, _, _, _, _, _ = NewRouterWithSyncs(w.deps)
	w.follows = append(w.follows, containers)
}

// close stops the steps its requests left to the background, which would otherwise go on with the database closed
// and write to the log of the tests after this one, and then closes the database.
func (w *twoProjects) close() {
	for _, s := range w.follows {
		s.Stop()
	}
	w.store.Close()
}

func newTwoProjects(t *testing.T, database string, before *twoProjects) *twoProjects {
	t.Helper()
	store, err := storepkg.NewPostgres(database)
	if err != nil {
		t.Fatal(err)
	}
	w := &twoProjects{t: t, database: database, store: store, vms: &recordingProvisioner{}, networks: &recordingNetworkProvisioner{},
		pods:  &fakeContainerCluster{pods: map[string]*domain.ContainerPod{}, fail: map[string]int{}, logs: "log"},
		k8s:   &fakeKubernetes{states: map[string]*domain.KubernetesControlPlaneState{}, nodes: map[string]bool{}, vms: map[string]string{}, unfinished: map[string]bool{}},
		cache: &recordingImageCache{}, console: &recordingConsoleStreamer{}, reader: &lbReader{ips: map[string]string{}},
		halted: &fakeSnapshotReader{states: map[string]kubevirt.SnapshotState{}, halted: map[string]bool{}}, volumes: fakeVolumeStates{}}
	if before != nil { // the cluster goes on as it was
		w.reader, w.halted, w.volumes = before.reader, before.halted, before.volumes
		for id, pod := range before.pods.pods {
			w.pods.pods[id] = copyPod(pod)
		}
		for id, state := range before.k8s.states {
			copied := *state
			w.k8s.states[id] = &copied
		}
	}
	w.deps = Dependencies{Version: "test", Store: store, Provisioner: w.vms, NetworkProvisioner: w.networks,
		StatusReader: running{}, ConsoleStreamer: w.console, NetworkStatusReader: w.reader, BootLogReader: &fakeBootLogReader{log: "log"},
		ImageCache: w.cache, ImageUploader: &fakeUploader{}, ImageUploads: NewUploadTable(), ImageUploadMaxBytes: 1 << 30,
		FloatingIPNetwork: "external", FloatingIPRanges: []domain.IPRange{{First: netip.MustParseAddr("192.0.2.10"), Last: netip.MustParseAddr("192.0.2.40")}},
		VolumeStateReader: w.volumes, VolumeGrowth: fakeGrowth(true), SnapshotStateReader: w.halted, Containers: w.pods, VMUsage: store,
		Kubernetes: &Kubernetes{Store: store, ControlPlanes: w.k8s, Tenants: w.k8s, Workers: fakeWorkers{w.k8s}, Links: w.k8s,
			Versions: []string{"v1.37.0", "v1.36.0"}, MaxClusters: 9}}
	w.deps.Backups = &Backups{Store: store, Line: NewBackupLine(store, newFakeMover(), w.volumes, w.vms, 0), ReadMiBps: 40}
	w.route()
	return w
}

// running reads every VM as running, so that its console can be used.
type running struct{ fakeStatusReader }

func (running) VirtualMachineConsoleOpen(context.Context, domain.VirtualMachine) (bool, error) {
	return true, nil
}

func (running) GetVirtualMachineStatus(context.Context, domain.VirtualMachine) (string, error) {
	return "Running", nil
}

func (running) GetVirtualMachineDetail(_ context.Context, vm domain.VirtualMachine) (domain.VirtualMachineDetail, error) {
	return domain.VirtualMachineDetail{VirtualMachine: vm, RuntimeStatus: "Running", DataVolumePhase: "Succeeded", ConsoleAvailable: true}, nil
}

func (w *twoProjects) ask(method, project, path, body string) (int, string) {
	rec := httptest.NewRecorder()
	w.router.ServeHTTP(rec, httptest.NewRequest(method, "/api/v1/projects/"+project+path, strings.NewReader(body)))
	return rec.Code, rec.Body.String()
}

func (w *twoProjects) sql(statement string, args ...any) {
	w.t.Helper()
	conn, err := pgx.Connect(context.Background(), w.database)
	if err != nil {
		w.t.Fatal(err)
	}
	defer conn.Close(context.Background())
	if _, err := conn.Exec(context.Background(), statement, args...); err != nil {
		w.t.Fatalf("%s: %v", statement, err)
	}
}

// fill gives a project one of everything through the API. All names have prefix, and all addresses begin with net.
func (w *twoProjects) fill(project, prefix, net string) things {
	w.t.Helper()
	if _, err := w.store.CreateProject(context.Background(), project, prefix+"-project", ""); err != nil {
		w.t.Fatal(err)
	}
	made := things{"freeCIDR": net + "192.0/24"}
	add := func(kind, path, body string) string {
		w.t.Helper()
		for token, id := range made {
			body = strings.ReplaceAll(body, "<"+token+">", id)
			path = strings.ReplaceAll(path, "<"+token+">", id)
		}
		body = strings.ReplaceAll(body, "NAME", prefix+"-"+strings.ToLower(kind))
		code, answer := w.ask("POST", project, path, body)
		var got struct{ Data json.RawMessage }
		var one struct{ ID string }
		_ = json.Unmarshal([]byte(answer), &got)
		if strings.HasPrefix(string(got.Data), "[") {
			got.Data = got.Data[1 : len(got.Data)-1]
		}
		_ = json.Unmarshal(got.Data, &one)
		if code != http.StatusCreated || one.ID == "" {
			w.t.Fatalf("make %s: %d %s", kind, code, answer)
		}
		made[kind] = one.ID
		return one.ID
	}
	image := func(kind, format string) {
		id := add(kind, "/images", `{"name":"NAME","osType":"windows","sourceUrl":"http://example.com/`+kind+`","format":"`+format+`"}`)
		w.sql(`UPDATE images SET status = 'Ready', cache_status = 'Ready' WHERE id = $1`, id)
	}
	add("network", "/networks", `{"name":"NAME","cidr":"`+net+`0.0/17"}`)
	add("freeNetwork", "/networks", `{"name":"NAME","cidr":"`+net+`128.0/17"}`)
	add("subnet", "/networks/<network>/subnets", `{"name":"NAME","cidr":"`+net+`1.0/24","type":"public"}`)
	add("freeSubnet", "/networks/<network>/subnets", `{"name":"NAME","cidr":"`+net+`2.0/24","type":"private"}`)
	add("group", "/security-groups", `{"name":"NAME","networkId":"<network>"}`)
	add("freeGroup", "/security-groups", `{"name":"NAME","networkId":"<network>"}`)
	add("rule", "/security-groups/<group>/rules", `{"rules":[{"direction":"inbound","protocol":"tcp","portMin":22,"portMax":22,"remoteCidr":"`+net+`9.0/24"}]}`)
	image("image", "disk")
	image("iso", "iso")
	image("driverISO", "iso")
	const vm = `{"name":"NAME","machineTypeId":"medium","subnetId":"<subnet>","securityGroupIds":["<group>"],`
	for i, kind := range []string{"vm", "usedVM"} {
		w.reader.ips[add(kind, "/vms", vm+`"imageId":"platform-cirros"}`)] = fmt.Sprintf("%s1.%d", net, 200+i)
	}
	add("isoVM", "/vms", vm+`"boot":{"iso":"<iso>","driverIso":"<driverISO>","osType":"windows"}}`)
	for _, kind := range []string{"vm", "usedVM", "isoVM"} {
		w.halted.halted[made[kind]] = true
	}
	w.volumes[add("volume", "/volumes", `{"name":"NAME","sizeGiB":1}`)] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	w.volumes[add("usedVolume", "/volumes", `{"name":"NAME","sizeGiB":1,"vmId":"<usedVM>"}`)] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	w.volumes[add("isoVolume", "/volumes", `{"name":"NAME","sizeGiB":1,"vmId":"<isoVM>"}`)] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	w.halted.states[add("snapshot", "/snapshots", `{"name":"NAME","volumeId":"<volume>"}`)] = kubevirt.SnapshotState{Status: kubevirt.SnapshotReady}
	w.halted.states[add("rootSnapshot", "/snapshots", `{"name":"NAME","vmId":"<vm>"}`)] = kubevirt.SnapshotState{Status: kubevirt.SnapshotReady}
	for _, kind := range []string{"volumeRevertSnapshot", "vmRevertSnapshot", "imageSnapshot", "copiedSnapshot"} {
		w.halted.states[add(kind, "/snapshots", `{"name":"NAME","volumeId":"<volume>"}`)] = kubevirt.SnapshotState{Status: kubevirt.SnapshotReady}
	}
	w.volumes[add("copy", "/volumes", `{"name":"NAME","snapshotId":"<copiedSnapshot>"}`)] = kubevirt.VolumeState{Status: kubevirt.VolumeCreating}
	image("filling", "disk")
	w.sql(`UPDATE volumes SET reverting_to = $2 WHERE id = $1`, made["usedVolume"], made["volumeRevertSnapshot"])
	w.sql(`UPDATE virtual_machines SET reverting_to = $2 WHERE id = $1`, made["usedVM"], made["vmRevertSnapshot"])
	w.sql(`UPDATE images SET source_snapshot_id = $2, cache_status = 'Pending' WHERE id = $1`, made["filling"], made["imageSnapshot"])
	w.sql(`UPDATE snapshots SET ready_at = now()`) // or it is written down when somebody looks at them
	w.backups(project, add)
	add("container", "/containers", `{"name":"NAME","image":"nginx:1.27","cpuMillis":500,"memoryBytes":536870912,"subnetId":"<subnet>","securityGroupIds":["<group>"]}`)
	add("loadBalancer", "/load-balancers", `{"name":"NAME","subnetId":"<subnet>","listeners":[{"port":80,"targetPort":80,"vmIds":["<usedVM>"]}]}`)
	add("floatingIP", "/floating-ips", "")
	used := add("usedFloatingIP", "/floating-ips", "")
	if code, answer := w.ask("PUT", project, "/floating-ips/"+used+"/target", `{"type":"vm","id":"`+made["usedVM"]+`"}`); code != http.StatusOK {
		w.t.Fatalf("attach: %d %s", code, answer)
	}
	add("cluster", "/kubernetes-clusters", `{"name":"NAME","version":"v1.36.0","subnetId":"<subnet>","machineTypeId":"large","workerCount":0}`)
	w.k8s.states[made["cluster"]] = &domain.KubernetesControlPlaneState{Ready: true, Version: "v1.36.0", Endpoint: net + "250.1"}
	return made
}

// touched says what was asked of the cluster.
func (w *twoProjects) touched() string {
	for _, c := range []struct {
		what  string
		quiet bool
	}{
		{"virtual machines or disks", reflect.DeepEqual(w.vms, &recordingProvisioner{})},
		{"networks", reflect.DeepEqual(w.networks, &recordingNetworkProvisioner{})},
		{"containers", len(w.pods.calls) == 0},
		{"kubernetes clusters", len(w.k8s.calls) == 0},
		{"image caches", len(w.cache.deleted) == 0},
		{"consoles", !w.console.called && !w.console.screenCalled},
	} {
		if !c.quiet {
			return c.what
		}
	}
	return ""
}

// tables is all that is in the database.
func (w *twoProjects) tables() map[string]string {
	w.t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, w.database)
	if err != nil {
		w.t.Fatal(err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public'`)
	if err != nil {
		w.t.Fatal(err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		w.t.Fatal(err)
	}
	all := map[string]string{}
	for _, name := range names {
		var text string
		if err := conn.QueryRow(ctx, `SELECT coalesce(string_agg(r::text, E'\n' ORDER BY r::text), '') FROM `+pgx.Identifier{name}.Sanitize()+` r`).Scan(&text); err != nil {
			w.t.Fatal(err)
		}
		all[name] = text
	}
	return all
}

// nobodys returns IDs like these that nothing has.
func nobodys(ids things) things {
	out := things{}
	for kind, id := range ids {
		if strings.Contains(id, secret) {
			out[kind] = strings.Replace(id, secret, "none", 1)
			continue
		}
		last := "a"
		if strings.HasSuffix(id, last) {
			last = "b"
		}
		out[kind] = id[:len(id)-1] + last
	}
	out["freeCIDR"] = ids["freeCIDR"]
	return out
}

// with puts IDs into a call: of the kinds in foreign from other, the rest from own. It returns the IDs from other.
func (c projectCall) with(own, other things, foreign []string) (path, body string, used []string) {
	put := func(text string) string {
		return kindToken.ReplaceAllStringFunc(text, func(token string) string {
			kind := strings.Trim(token, "<>")
			if slices.Contains(foreign, kind) {
				used = append(used, other[kind])
				return other[kind]
			}
			return own[kind]
		})
	}
	return put(c.path), put(c.body), used
}

func kindsIn(text string) (kinds []string) {
	for _, m := range kindToken.FindAllStringSubmatch(text, -1) {
		if m[1] != "freeCIDR" {
			kinds = append(kinds, m[1])
		}
	}
	return kinds
}

// projectRoutes are the routes of a project, as in projectCalls.
func projectRoutes(t *testing.T) (routes []string) {
	t.Helper()
	err := chi.Walk(NewRouter("test", &fakeCatalogStore{}).(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if rest, ok := strings.CutPrefix(route, "/api/v1/projects/{projectID}/"); ok {
			routes = append(routes, method+" /"+strings.TrimSuffix(rest, "/"))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return routes
}

// A new route of a project, and a new field that names a thing, fail here until projectCalls has them.
func TestProjectCallsAreComplete(t *testing.T) {
	routes := projectRoutes(t)
	if len(routes) < 60 {
		t.Errorf("walked only %d routes", len(routes))
	}
	for _, route := range routes {
		calls := projectCalls[route]
		if len(calls) == 0 {
			t.Errorf("%s: say in projectCalls how it is called", route)
		}
		for _, c := range calls {
			// Each ID in the path must be tried, but for {index}, which is no ID.
			path, _, _ := strings.Cut(c.path, "?")
			if want := len(pathParam.FindAllString(strings.Replace(route, "{index}", "", 1), -1)); len(kindsIn(path)) != want {
				t.Errorf("%s: %s names %d things in its path, want %d", route, c.path, len(kindsIn(path)), want)
			}
		}
	}
	for route := range projectCalls {
		if !slices.Contains(routes, route) {
			t.Errorf("%s: there is no such route", route)
		}
	}

	known := map[string]string{"machineTypeId": "for all projects", "userIds": "only for admins", "projectIds": "only for admins"}
	key := regexp.MustCompile(`"(\w+)":\[?"<`)
	for _, calls := range projectCalls {
		for _, c := range calls {
			for _, m := range key.FindAllStringSubmatch(c.body, -1) {
				known[m[1]] = "tried"
			}
		}
	}
	names := regexp.MustCompile(`json:"(\w*(?:Ids?|[iI]so))[",]`)
	found := 0
	for _, dir := range []string{".", "../domain"} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		for _, file := range files {
			if strings.HasSuffix(file, "_test.go") {
				continue
			}
			parsed, err := parser.ParseFile(token.NewFileSet(), file, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			ast.Inspect(parsed, func(n ast.Node) bool {
				// Of the domain only what comes in; the rest is what goes out.
				if spec, ok := n.(*ast.TypeSpec); ok && dir != "." && !strings.HasSuffix(spec.Name.Name, "Input") {
					return false
				}
				field, ok := n.(*ast.Field)
				if !ok || field.Tag == nil {
					return true
				}
				if m := names.FindStringSubmatch(field.Tag.Value); m != nil {
					found++
					if known[m[1]] == "" {
						t.Errorf("%s: a body can name a thing in %q; say in projectCalls how", file, m[1])
					}
				}
				return true
			})
		}
	}
	if found < 15 {
		t.Errorf("found only %d fields that name things", found)
	}

	// A query can name a thing too.
	asked := map[string]string{"follow": "a switch", "range": "a time", "includeDisabled": "a switch", "createdAt": "a time", "vmCreatedAt": "a time",
		"since": "only for admins", "result": "only for admins", "q": "only for admins", "projectId": "only for admins", "before": "only for admins"}
	for _, calls := range projectCalls {
		for _, c := range calls {
			for _, m := range regexp.MustCompile(`[?&](\w+)=<`).FindAllStringSubmatch(c.path, -1) {
				asked[m[1]] = "tried"
			}
		}
	}
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	queries := 0
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		text, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`(?i:query\(\)|query)\.(?:Get|Has)\("(\w+)"\)`).FindAllStringSubmatch(string(text), -1) {
			queries++
			if asked[m[1]] == "" {
				t.Errorf("%s: a query can name a thing in %q; say in projectCalls how", file, m[1])
			}
		}
	}
	if queries < 10 {
		t.Errorf("found only %d values of queries", queries)
	}
}

// testDatabases makes databases that go when their test ends, as copies of template when it is not empty.
type testDatabases struct {
	admin string
	conn  *pgx.Conn
	made  int
	stamp int64
}

func newTestDatabases(t *testing.T) *testDatabases {
	t.Helper()
	admin := os.Getenv("FJORD_STORE_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("FJORD_STORE_TEST_DATABASE_URL is required")
	}
	conn, err := pgx.Connect(context.Background(), admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(context.Background()) }) // after the cleanups that use it
	return &testDatabases{admin: admin, conn: conn, stamp: time.Now().UnixNano()}
}

func (d *testDatabases) create(t *testing.T, template string) (name, address string) {
	t.Helper()
	ctx := context.Background()
	d.made++
	name = fmt.Sprintf("other_projects_test_%d_%d", d.stamp, d.made)
	statement := "CREATE DATABASE " + name
	if template != "" {
		statement += " TEMPLATE " + template
	}
	if _, err := d.conn.Exec(ctx, statement); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := d.conn.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	at, err := url.Parse(d.admin)
	if err != nil {
		t.Fatal(err)
	}
	at.Path = "/" + name
	return name, at.String()
}

func quietLog(t *testing.T) {
	log.SetOutput(io.Discard)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
}

// Somebody in the project "mine" names things of the project "theirs": in the path, in the query and in the body, one at
// a time and all in the path at once. Nothing may happen, and the answer must be the one for a thing that is not there.
func TestThingsOfOtherProjects(t *testing.T) {
	ctx := context.Background()
	databases := newTestDatabases(t)
	quietLog(t)
	template, address := databases.create(t, "")
	first := newTwoProjects(t, address, nil)
	if err := first.store.ApplySchema(ctx); err != nil {
		t.Fatal(err)
	}
	mine := first.fill("mine", "own", "10.55.")
	theirs := first.fill("theirs", secret, secretNet)
	missing := nobodys(theirs)
	first.close()
	// What still ran in the background must not hold the template.
	if _, err := databases.conn.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1`, template); err != nil {
		t.Fatal(err)
	}

	for _, route := range slices.Sorted(maps.Keys(projectCalls)) {
		method, _, _ := strings.Cut(route, " ")
		for i, c := range projectCalls[route] {
			t.Run(fmt.Sprintf("%s#%d", route, i), func(t *testing.T) {
				_, address := databases.create(t, template)
				w := newTwoProjects(t, address, first)
				defer w.close()
				before := w.tables()

				pathOnly, _, _ := strings.Cut(c.path, "?")
				var tries [][]string
				for _, kind := range slices.Compact(slices.Sorted(slices.Values(kindsIn(c.path + c.body)))) {
					tries = append(tries, []string{kind})
				}
				if inPath := kindsIn(pathOnly); len(inPath) > 1 {
					tries = append(tries, inPath)
				}
				if all := kindsIn(c.path + c.body); len(all) > 1 {
					tries = append(tries, all)
				}
				// ask answers with the IDs that were asked for taken out.
				ask := func(other things, foreign []string) (int, string) {
					path, body, used := c.with(mine, other, foreign)
					code, answer := w.ask(method, "mine", path, body)
					for _, id := range used {
						answer = strings.ReplaceAll(answer, id, "<id>")
					}
					return code, answer
				}
				leaks := func(answer string) bool {
					if strings.Contains(answer, secret) || strings.Contains(answer, secretNet) {
						return true
					}
					for kind, id := range theirs {
						if kind != "freeCIDR" && strings.Contains(answer, id) {
							return true
						}
					}
					return false
				}
				notThere := map[string]bool{}
				for _, foreign := range tries {
					wantCode, want := ask(missing, foreign)
					code, answer := ask(theirs, foreign)
					notThere[fmt.Sprint(wantCode, want)] = true
					if code != wantCode || answer != want {
						t.Errorf("%v of another project: %d %s\nthat is not there: %d %s", foreign, code, answer, wantCode, want)
					}
					if method != http.MethodGet && (code < 400 || code >= 500) || code >= 500 {
						t.Errorf("%v of another project: %d %s", foreign, code, answer)
					}
					if leaks(answer) {
						t.Errorf("%v of another project: the answer tells of it: %s", foreign, answer)
					}
				}
				if what := w.touched(); what != "" {
					t.Errorf("the %s of the cluster were touched", what)
				}
				after := w.tables()
				for name := range before {
					if before[name] != after[name] {
						t.Errorf("table %s changed\nfrom %s\nto   %s", name, before[name], after[name])
					}
				}

				// The same call with own things works, or the refusals above say nothing.
				code, answer := ask(nil, nil)
				if c.own == 0 && code >= 300 || c.own != 0 && code != c.own {
					t.Errorf("with own things: %d %s", code, answer)
				}
				if notThere[fmt.Sprint(code, answer)] {
					t.Errorf("own things are answered like ones that are not there: %d %s", code, answer)
				}
				if leaks(answer) {
					t.Errorf("the answer about own things tells of another project: %s", answer)
				}
			})
		}
	}
}

// slowDisks and slowNetworks keep what "theirs" changes in the cluster going until free is closed.
type slowDisks struct {
	*recordingProvisioner
	busy chan string
	free chan struct{}
}

func (p slowDisks) AttachVolume(context.Context, string, domain.Volume) error {
	p.busy <- "attach"
	<-p.free
	return nil
}

func (p slowDisks) DeleteSnapshot(context.Context, domain.Snapshot) error {
	p.busy <- "snapshot"
	<-p.free
	return nil
}

type slowNetworks struct {
	*recordingNetworkProvisioner
	busy chan string
	free chan struct{}
}

func (p slowNetworks) ChangeSecurityGroup(context.Context, domain.SecurityGroupDetail) error {
	p.busy <- "group"
	<-p.free
	return nil
}

// Changes in one project go on beside those in another.
func TestLocksGoByProject(t *testing.T) {
	databases := newTestDatabases(t)
	quietLog(t)
	_, address := databases.create(t, "")
	w := newTwoProjects(t, address, nil)
	defer w.close()
	if err := w.store.ApplySchema(context.Background()); err != nil {
		t.Fatal(err)
	}
	mine := w.fill("mine", "own", "10.55.")
	theirs := w.fill("theirs", secret, secretNet)
	w.deps.Provisioner = slowDisks{w.vms, make(chan string), make(chan struct{})}
	w.deps.NetworkProvisioner = slowNetworks{w.networks, make(chan string), make(chan struct{})}
	w.route()
	disks, networks := w.deps.Provisioner.(slowDisks), w.deps.NetworkProvisioner.(slowNetworks)

	var changes sync.WaitGroup
	defer changes.Wait()
	defer close(disks.free)
	defer close(networks.free)
	for _, c := range []struct {
		method, path, body string
		busy               chan string
	}{
		{"POST", "/volumes/" + theirs["volume"] + "/attach", `{"vmId":"` + theirs["vm"] + `"}`, disks.busy},
		{"DELETE", "/snapshots/" + theirs["rootSnapshot"], "", disks.busy},
		{"POST", "/security-groups/" + theirs["group"] + "/rules", `{"rules":[{"direction":"inbound","protocol":"all","remoteCidr":"10.1.0.0/16"}]}`, networks.busy},
	} {
		changes.Go(func() { w.ask(c.method, "theirs", c.path, c.body) })
		select {
		case <-c.busy:
		case <-time.After(patience):
			t.Fatalf("%s %s never got to the cluster", c.method, c.path)
		}
	}
	// Name only what is being changed.
	theirs["usedVM"], theirs["isoVM"], theirs["usedVolume"] = theirs["vm"], theirs["vm"], theirs["volume"]
	theirs["freeNetwork"] = theirs["network"]
	for kind := range theirs {
		if strings.HasSuffix(strings.ToLower(kind), "snapshot") {
			theirs[kind] = theirs["rootSnapshot"]
		}
	}
	missing := nobodys(theirs)

	for _, route := range slices.Sorted(maps.Keys(projectCalls)) {
		method, _, _ := strings.Cut(route, " ")
		for _, c := range projectCalls[route] {
			for _, kind := range slices.Compact(slices.Sorted(slices.Values(kindsIn(c.path + c.body)))) {
				ask := func(other things) (code int) {
					path, body, _ := c.with(mine, other, []string{kind})
					answered := make(chan int, 1)
					changes.Go(func() {
						code, _ := w.ask(method, "mine", path, body)
						answered <- code
					})
					select {
					case code = <-answered:
					case <-time.After(patience): // code stays 0
					}
					return code
				}
				if want, got := ask(missing), ask(theirs); got != want || got == 0 {
					t.Errorf("%s %s: %s: %d, want %d", route, c.body, kind, got, want)
				}
			}
		}
	}
}

// backups gives a project two ready backups of a volume of their own, one of its VM, and a volume being made from one and one held.
func (w *twoProjects) backups(project string, add func(kind, path, body string) string) {
	w.t.Helper()
	ctx := context.Background()
	if _, err := w.store.AdoptStoreID(ctx, "store-a"); err != nil {
		w.t.Fatal(err)
	}
	if err := w.store.RecordStoreCheck(ctx, storepkg.StoreCheck{StoreID: "store-a", FreeBytes: 1 << 40, TotalBytes: 1 << 41}, ""); err != nil {
		w.t.Fatal(err)
	}
	w.volumes[add("backedVolume", "/volumes", `{"name":"NAME","sizeGiB":1}`)] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	for _, kind := range []string{"backup", "freeBackup"} {
		id := add(kind, "/backups", `{"name":"NAME","volumeId":"<backedVolume>"}`)
		b, err := w.store.GetBackup(ctx, project, id)
		if err != nil {
			w.t.Fatal(err)
		}
		if err := w.store.StartBackupWork(ctx, domain.BackupWork{Kind: storepkg.BackupWorkBackup, Backup: b}); err != nil {
			w.t.Fatal(err)
		}
		if err := w.store.FinishBackup(ctx, id, []domain.BackupDisk{{File: "disk-0.img.gz", SizeBytes: b.SizeBytes}}, ""); err != nil {
			w.t.Fatal(err)
		}
	}
	vmBackup := add("vmBackup", "/backups", `{"name":"NAME","vmId":"<vm>"}`)
	b, err := w.store.GetBackup(ctx, project, vmBackup)
	if err != nil {
		w.t.Fatal(err)
	}
	if err := w.store.StartBackupWork(ctx, domain.BackupWork{Kind: storepkg.BackupWorkBackup, Backup: b}); err != nil {
		w.t.Fatal(err)
	}
	if err := w.store.FinishBackup(ctx, vmBackup, []domain.BackupDisk{{File: "disk-0.img.gz", SizeBytes: b.SizeBytes}}, ""); err != nil {
		w.t.Fatal(err)
	}
	w.volumes[add("restoringVolume", "/backups/<backup>/volumes", `{"name":"NAME"}`)] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	held := add("heldVolume", "/backups/<backup>/volumes", `{"name":"NAME"}`)
	w.volumes[held] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	if err := w.store.HoldQueuedRestore(ctx, held, "found attached"); err != nil {
		w.t.Fatal(err)
	}
}
