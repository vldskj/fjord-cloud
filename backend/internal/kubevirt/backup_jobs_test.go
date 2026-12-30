package kubevirt

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	storagev1 "k8s.io/api/storage/v1"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func testMover(objects ...runtime.Object) (*MoverJobs, *fake.Clientset) {
	client := fake.NewSimpleClientset(objects...)
	m := NewMoverJobs("fjord-vms", client, MoverSettings{Image: "ghcr.io/x/fjord-api:abc", StoreClaim: "fjord-backups",
		ReadMiBps: 40, AvoidControlPlane: true})
	return m, client
}

var testBackup = domain.Backup{ID: "platform-bk-1a2b3c", ProjectID: "platform", SourceID: "platform-data-9f8e7d",
	SourceDiskGeneration: 2, SizeBytes: 10 << 30}

// The pod of a backup sees the volume's disk read-only and the backup's own folder of the store, and nothing else:
// no token, no root, no added capability, a read-only root file system, and not on a control-plane node.
func TestBackupJobIsConfined(t *testing.T) {
	m, client := testMover()
	name, err := m.StartBackup(context.Background(), testBackup, 20, "store-a")
	if err != nil {
		t.Fatal(err)
	}
	job, err := client.BatchV1().Jobs("fjord-vms").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if name != MoverJobName("backup", testBackup.ID) || len(name) > 63 || job.Annotations["fjord-cloud.io/backup-id"] != testBackup.ID || job.Labels["app.kubernetes.io/name"] != "fjord-mover" {
		t.Fatalf("job %s %v %v", name, job.Labels, job.Annotations)
	}
	spec := job.Spec
	if *spec.BackoffLimit != 0 || spec.ActiveDeadlineSeconds == nil || *spec.ActiveDeadlineSeconds != int64(10<<30)/(40<<20)*3+1800 {
		t.Fatalf("limits %v %v", *spec.BackoffLimit, spec.ActiveDeadlineSeconds)
	}
	pod := spec.Template.Spec
	sc := pod.SecurityContext
	if pod.RestartPolicy != corev1.RestartPolicyNever || pod.AutomountServiceAccountToken == nil || *pod.AutomountServiceAccountToken ||
		*sc.RunAsUser != 107 || *sc.RunAsGroup != 107 || *sc.FSGroup != 107 || !*sc.RunAsNonRoot ||
		sc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault || spec.Template.Labels["app.kubernetes.io/name"] != "fjord-mover" {
		t.Fatalf("pod security %+v", pod)
	}
	if pod.EnableServiceLinks == nil || *pod.EnableServiceLinks {
		t.Fatal("service links on")
	}
	term := pod.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions[0]
	if term.Key != "node-role.kubernetes.io/control-plane" || term.Operator != corev1.NodeSelectorOpDoesNotExist {
		t.Fatalf("affinity %+v", term)
	}
	if len(pod.Containers) != 1 {
		t.Fatal("containers")
	}
	c := pod.Containers[0]
	csc := c.SecurityContext
	if c.Image != "ghcr.io/x/fjord-api:abc" || *csc.AllowPrivilegeEscalation || !*csc.ReadOnlyRootFilesystem ||
		len(csc.Capabilities.Drop) != 1 || csc.Capabilities.Drop[0] != "ALL" || len(csc.Capabilities.Add) != 0 {
		t.Fatalf("container %+v", c)
	}
	if got := strings.Join(c.Command, " "); got != "/fjord-mover backup --source /source/disk.img --store /store --read-mibps 40 --reserve-percent 20 --mark-dir /mark --store-id store-a" {
		t.Fatalf("command %s", got)
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, vm := range c.VolumeMounts {
		mounts[strings.TrimPrefix(vm.MountPath, "/")] = vm
	}
	// The store's mark, read-only, to check it is the store this database knows.
	if !mounts["mark"].ReadOnly || mounts["mark"].SubPath != ".fjord-store" || mounts["mark"].MountPath != "/mark" {
		t.Fatalf("mark %+v", mounts["mark"])
	}
	if len(mounts) != 3 || !mounts["source"].ReadOnly || mounts["source"].MountPath != "/source" ||
		mounts["store"].ReadOnly || mounts["store"].SubPath != "platform/platform-bk-1a2b3c" || mounts["store"].MountPath != "/store" {
		t.Fatalf("mounts %+v", mounts)
	}
	claims := map[string]*corev1.PersistentVolumeClaimVolumeSource{}
	for _, v := range pod.Volumes {
		claims[v.Name] = v.PersistentVolumeClaim
	}
	if claims["source"].ClaimName != "platform-data-9f8e7d-volume-r2" || !claims["source"].ReadOnly || claims["store"].ClaimName != "fjord-backups" {
		t.Fatalf("claims %+v %+v", claims["source"], claims["store"])
	}
	if c.Resources.Limits.Memory().IsZero() {
		t.Fatal("no memory limit")
	}
}

// A restore reads the backup's folder read-only and writes the new volume's disk; a delete sees only the backup's
// folder; a check sees the whole store, read-only unless it is to mark it.
func TestOtherJobsMountWhatTheyNeed(t *testing.T) {
	m, client := testMover(targetClaim("platform-new-112233-volume", "uid-1"))
	ctx := context.Background()
	mountsOf := func(name string) (string, map[string]corev1.VolumeMount, map[string]string) {
		t.Helper()
		job, err := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		c := job.Spec.Template.Spec.Containers[0]
		mounts := map[string]corev1.VolumeMount{}
		for _, vm := range c.VolumeMounts {
			mounts[strings.TrimPrefix(vm.MountPath, "/")] = vm
		}
		claims := map[string]string{}
		for _, v := range job.Spec.Template.Spec.Volumes {
			claims[v.Name] = v.PersistentVolumeClaim.ClaimName
		}
		return strings.Join(c.Command, " "), mounts, claims
	}
	v := domain.Volume{ID: "platform-new-112233", ProjectID: "platform", SizeBytes: 10 << 30}
	name, err := m.StartRestore(ctx, testBackup, v, "store-a")
	if err != nil {
		t.Fatal(err)
	}
	cmd, mounts, claims := mountsOf(name)
	if cmd != "/fjord-mover restore --store /store --target /target/disk.img --target-bytes 10737418240 --read-mibps 40 --mark-dir /mark --store-id store-a" || !mounts["store"].ReadOnly || !mounts["mark"].ReadOnly ||
		mounts["store"].SubPath != "platform/platform-bk-1a2b3c" || mounts["target"].ReadOnly || claims["target"] != "platform-new-112233-volume" {
		t.Fatalf("restore %s %+v %+v", cmd, mounts, claims)
	}
	name, err = m.StartDelete(ctx, testBackup, "store-a")
	if err != nil {
		t.Fatal(err)
	}
	cmd, mounts, claims = mountsOf(name)
	if cmd != "/fjord-mover delete --store /store --mark-dir /mark --store-id store-a" || len(mounts) != 2 || !mounts["mark"].ReadOnly || mounts["store"].ReadOnly || mounts["store"].SubPath != "platform/platform-bk-1a2b3c" {
		t.Fatalf("delete %s %+v %+v", cmd, mounts, claims)
	}
	name, err = m.StartCheck(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	cmd, mounts, _ = mountsOf(name)
	if cmd != "/fjord-mover check --store /store" || !mounts["store"].ReadOnly || mounts["store"].SubPath != "" {
		t.Fatalf("check %s %+v", cmd, mounts)
	}
	if err := client.BatchV1().Jobs("fjord-vms").Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	name, err = m.StartCheck(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	cmd, mounts, _ = mountsOf(name)
	if cmd != "/fjord-mover check --store /store --mark" || mounts["store"].ReadOnly {
		t.Fatalf("mark %s %+v", cmd, mounts)
	}
}

// Starting the same work again finds the Job that is there, and does not make a second.
func TestStartIsOnce(t *testing.T) {
	m, client := testMover()
	ctx := context.Background()
	a, err := m.StartBackup(ctx, testBackup, 20, "store-a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.StartBackup(ctx, testBackup, 20, "store-a")
	if err != nil || a != b {
		t.Fatalf("again: %s %s %v", a, b, err)
	}
	jobs, _ := client.BatchV1().Jobs("fjord-vms").List(ctx, metav1.ListOptions{})
	if len(jobs.Items) != 1 {
		t.Fatalf("%d jobs", len(jobs.Items))
	}
}

func moverPod(job string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: job + "-x", Namespace: "fjord-vms", Labels: map[string]string{"job-name": job}},
		Status: corev1.PodStatus{Phase: phase}}
}

// What a Job says: running with its progress, done with its result, failed with why; and gone only when both the
// Job and its pod are.
func TestJobState(t *testing.T) {
	m, client := testMover()
	ctx := context.Background()
	name, _ := m.StartBackup(ctx, testBackup, 20, "store-a")
	logs := "progress 1048576\nprogress 2097152\n"
	m.logs = func(context.Context, string) (string, error) { return logs, nil }
	client.CoreV1().Pods("fjord-vms").Create(ctx, moverPod(name, corev1.PodRunning), metav1.CreateOptions{})
	s, err := m.State(ctx, name)
	if err != nil || s.Gone || s.Done || s.Failed || s.Progress != 2097152 {
		t.Fatalf("running %+v %v", s, err)
	}
	job, _ := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
	job.Status.Succeeded = 1
	client.BatchV1().Jobs("fjord-vms").UpdateStatus(ctx, job, metav1.UpdateOptions{})
	logs += `result {"version":1}` + "\n"
	if s, _ := m.State(ctx, name); !s.Done || s.Result != `{"version":1}` {
		t.Fatalf("done %+v", s)
	}
	job.Status.Succeeded, job.Status.Failed = 0, 1
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "DeadlineExceeded", Message: "Job was active longer than specified deadline"}}
	client.BatchV1().Jobs("fjord-vms").UpdateStatus(ctx, job, metav1.UpdateOptions{})
	logs = "progress 5\nerror the backup store has no room for this disk\n"
	if s, _ := m.State(ctx, name); !s.Failed || s.Message != "the backup store has no room for this disk" {
		t.Fatalf("failed %+v", s)
	}
	logs = ""
	if s, _ := m.State(ctx, name); !s.Failed || !strings.Contains(s.Message, "DeadlineExceeded") {
		t.Fatalf("failed without a log %+v", s)
	}
	gone, err := m.Remove(ctx, name)
	if err != nil || gone {
		t.Fatalf("removed while its pod is there: %v %v", gone, err)
	}
	client.CoreV1().Pods("fjord-vms").Delete(ctx, name+"-x", metav1.DeleteOptions{})
	if gone, err := m.Remove(ctx, name); err != nil || !gone {
		t.Fatalf("gone: %v %v", gone, err)
	}
	if s, _ := m.State(ctx, name); !s.Gone {
		t.Fatalf("state of a gone job %+v", s)
	}
}

// A Job is not made for work that does not name its backup and project, nor without the store's mark: its folder would
// then be the project's, or the whole store, or another store.
func TestJobsNeedIDs(t *testing.T) {
	m, client := testMover()
	ctx := context.Background()
	v := domain.Volume{ID: "platform-new-112233", ProjectID: "platform"}
	for name, start := range map[string]func() (string, error){
		"no backup ID": func() (string, error) { b := testBackup; b.ID = ""; return m.StartBackup(ctx, b, 20, "store-a") },
		"no project":   func() (string, error) { b := testBackup; b.ProjectID = ""; return m.StartDelete(ctx, b, "store-a") },
		"no volume ID": func() (string, error) {
			return m.StartRestore(ctx, testBackup, domain.Volume{ProjectID: "platform"}, "store-a")
		},
		"no store mark": func() (string, error) { return m.StartRestore(ctx, testBackup, v, "") },
		"a path":        func() (string, error) { b := testBackup; b.ID = "../x"; return m.StartDelete(ctx, b, "store-a") },
	} {
		if _, err := start(); err == nil {
			t.Errorf("%s: started", name)
		}
	}
	if jobs, _ := client.BatchV1().Jobs("fjord-vms").List(ctx, metav1.ListOptions{}); len(jobs.Items) != 0 {
		t.Fatalf("%d jobs", len(jobs.Items))
	}
}

// A check's list comes in lines, one backup each, and its last line counts them: a list of thousands is read whole,
// and a log cut short is told, not taken for a store without those backups.
func TestCheckListIsWhole(t *testing.T) {
	m, client := testMover()
	ctx := context.Background()
	name, _ := m.StartCheck(ctx, false)
	client.CoreV1().Pods("fjord-vms").Create(ctx, moverPod(name, corev1.PodSucceeded), metav1.CreateOptions{})
	job, _ := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
	job.Status.Succeeded = 1
	client.BatchV1().Jobs("fjord-vms").UpdateStatus(ctx, job, metav1.UpdateOptions{})
	var lines strings.Builder
	for i := range 5000 {
		fmt.Fprintf(&lines, "present project-%04d-abcdefabcdef/project-%04d-backup-name-012345abcdef\n", i, i)
	}
	result := `result {"storeId":"store-a","count":5000,"freeBytes":1,"totalBytes":2}` + "\n"
	logs := lines.String() + result
	m.logs = func(context.Context, string) (string, error) { return logs, nil }
	s, err := m.State(ctx, name)
	if err != nil || !s.Done || s.Failed {
		t.Fatalf("state %+v %v", s.Failed, err)
	}
	var c CheckResult
	if err := json.Unmarshal([]byte(s.Result), &c); err != nil || c.StoreID != "store-a" || len(c.Present) != 5000 ||
		c.Present[4999] != "project-4999-abcdefabcdef/project-4999-backup-name-012345abcdef" || c.TotalBytes != 2 {
		t.Fatalf("result %d %v", len(c.Present), err)
	}
	logs = strings.Join(strings.Split(lines.String(), "\n")[100:], "\n") + result
	if s, _ := m.State(ctx, name); !s.Failed || !strings.Contains(s.Message, "4900 of 5000") {
		t.Fatalf("cut short %+v", s.Message)
	}
}

// A mover that finds data on the volume it is to fill says so apart from other failures, and so does one that finds
// another store.
func TestJobStateTellsRefusals(t *testing.T) {
	m, client := testMover(targetClaim("platform-new-112233-volume", "uid-1"))
	ctx := context.Background()
	name, _ := m.StartRestore(ctx, testBackup, domain.Volume{ID: "platform-new-112233", ProjectID: "platform"}, "store-a")
	client.CoreV1().Pods("fjord-vms").Create(ctx, moverPod(name, corev1.PodFailed), metav1.CreateOptions{})
	job, _ := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
	job.Status.Failed = 1
	client.BatchV1().Jobs("fjord-vms").UpdateStatus(ctx, job, metav1.UpdateOptions{})
	m.logs = func(context.Context, string) (string, error) {
		return "refused has-data\nerror the volume already holds data: a byte near offset 0 is not zero\n", nil
	}
	if s, _ := m.State(ctx, name); !s.Failed || s.Refused != RefusedHasData || !strings.Contains(s.Message, "already holds data") {
		t.Fatalf("has data %+v", s)
	}
	if s, _ := m.State(ctx, name); s.Blank {
		t.Fatal("blank without its line")
	}
	m.logs = func(context.Context, string) (string, error) {
		return "progress 1048576\nblank\nprogress 2097152\nerror the volume read back is not the backup's disk\n", nil
	}
	if s, _ := m.State(ctx, name); !s.Blank || !s.Failed {
		t.Fatalf("written to %+v", s)
	}
}

// A pod whose log cannot be read does not hold the line: a failed Job ends without it, and a running one is read as
// making no progress, which the line gives up on in time.
func TestJobStateWithoutLogs(t *testing.T) {
	m, client := testMover()
	ctx := context.Background()
	name, _ := m.StartBackup(ctx, testBackup, 20, "store-a")
	client.CoreV1().Pods("fjord-vms").Create(ctx, moverPod(name, corev1.PodRunning), metav1.CreateOptions{})
	m.logs = func(context.Context, string) (string, error) {
		return "", errors.New(`Get "https://10.9.8.7:10250/containerLogs/x": dial tcp 10.9.8.7:10250`)
	}
	if s, err := m.State(ctx, name); err != nil || s.Failed || s.Done || s.Progress != 0 {
		t.Fatalf("running %+v %v", s, err)
	}
	job, _ := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
	job.Status.Failed = 1
	client.BatchV1().Jobs("fjord-vms").UpdateStatus(ctx, job, metav1.UpdateOptions{})
	// The kubelet's error stays in the server's log: it names a node.
	if s, err := m.State(ctx, name); err != nil || !s.Failed || !strings.Contains(s.Message, "log could not be read") || strings.Contains(s.Message, "10.9.8.7") {
		t.Fatalf("failed %+v %v", s, err)
	}
	job, _ = client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue, Reason: "PodFailurePolicy", Message: "Container mover on node 10.9.8.7 failed"}}
	client.BatchV1().Jobs("fjord-vms").UpdateStatus(ctx, job, metav1.UpdateOptions{})
	if s, _ := m.State(ctx, name); !s.Failed || !strings.Contains(s.Message, "PodFailurePolicy") || strings.Contains(s.Message, "10.9.8.7") {
		t.Fatalf("the Job's own words %+v", s)
	}
}

func nfsPV(name, server, share string) *corev1.PersistentVolume {
	return &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}, Spec: corev1.PersistentVolumeSpec{
		PersistentVolumeSource: corev1.PersistentVolumeSource{CSI: &corev1.CSIPersistentVolumeSource{Driver: "nfs.csi.k8s.io",
			VolumeAttributes: map[string]string{"server": server, "share": share}}}}}
}

func boundClaim(name, pv string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "fjord-vms"}, Spec: corev1.PersistentVolumeClaimSpec{VolumeName: pv}}
}

// The store is on the same storage as the disks when their volumes are of the same NFS server; another server is
// another storage; anything else is not known.
func TestStoreStorage(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		objects []runtime.Object
		want    string
	}{
		"same": {[]runtime.Object{nfsPV("pv-s", "10.0.0.5", "/export"), nfsPV("pv-d", "10.0.0.5", "/export"),
			boundClaim("fjord-backups", "pv-s"), boundClaim("disk-volume", "pv-d")}, StoreSameStorage},
		"other server": {[]runtime.Object{nfsPV("pv-s", "10.0.0.6", "/backup"), nfsPV("pv-d", "10.0.0.5", "/export"),
			boundClaim("fjord-backups", "pv-s"), boundClaim("disk-volume", "pv-d")}, StoreOtherStorage},
		"store not bound": {[]runtime.Object{nfsPV("pv-d", "10.0.0.5", "/export"),
			boundClaim("fjord-backups", ""), boundClaim("disk-volume", "pv-d")}, StoreStorageUnknown},
		"no store": {[]runtime.Object{nfsPV("pv-d", "10.0.0.5", "/export"), boundClaim("disk-volume", "pv-d")}, StoreStorageUnknown},
		"not nfs": {[]runtime.Object{&corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-s"}}, nfsPV("pv-d", "10.0.0.5", "/export"),
			boundClaim("fjord-backups", "pv-s"), boundClaim("disk-volume", "pv-d")}, StoreStorageUnknown},
	} {
		m, _ := testMover(c.objects...)
		if got := m.StoreStorage(ctx, "disk-volume"); got != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}

// A VM's backup reads every one of its disks, read-only, in the backup's order: the root disk it had then, and each
// volume's disk; the deadline counts them all.
func TestVMBackupJobReadsEveryDisk(t *testing.T) {
	m, client := testMover()
	b := domain.Backup{ID: "platform-vbk-1a2b3c", ProjectID: "platform", Kind: domain.BackupKindVM, SourceID: "platform-web",
		SizeBytes: 12 << 30, Parts: []domain.BackupPart{
			{Kind: domain.BackupPartRootDisk, Name: "web", SizeBytes: 10 << 30, DiskGeneration: 1},
			{Kind: domain.BackupPartVolume, VolumeID: "platform-data-9f8e7d", Name: "data", SizeBytes: 2 << 30, DiskGeneration: 0},
		}}
	name, err := m.StartBackup(context.Background(), b, 20, "store-a")
	if err != nil {
		t.Fatal(err)
	}
	job, err := client.BatchV1().Jobs("fjord-vms").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if *job.Spec.ActiveDeadlineSeconds != int64(12<<30)/(40<<20)*3+1800 {
		t.Fatalf("deadline %d", *job.Spec.ActiveDeadlineSeconds)
	}
	pod := job.Spec.Template.Spec
	c := pod.Containers[0]
	if got := strings.Join(c.Command, " "); !strings.HasPrefix(got, "/fjord-mover backup --source /source-0/disk.img,/source-1/disk.img --store /store ") {
		t.Fatalf("command %s", got)
	}
	claims := map[string]*corev1.PersistentVolumeClaimVolumeSource{}
	for _, v := range pod.Volumes {
		claims[v.Name] = v.PersistentVolumeClaim
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, mt := range c.VolumeMounts {
		mounts[strings.TrimPrefix(mt.MountPath, "/")] = mt
	}
	for i, want := range []string{"platform-web-rootdisk-r1", "platform-data-9f8e7d-volume"} {
		source := fmt.Sprintf("source-%d", i)
		if claims[source] == nil || claims[source].ClaimName != want || !claims[source].ReadOnly || !mounts[source].ReadOnly || mounts[source].MountPath != "/"+source {
			t.Fatalf("%s: %+v %+v", source, claims[source], mounts[source])
		}
	}
	if len(mounts) != 4 {
		t.Fatalf("mounts %+v", mounts)
	}
	// A part that is not a disk this cloud names is not mounted.
	b.Parts[1].VolumeID = "../x"
	if _, err := m.StartBackup(context.Background(), b, 20, "store-a"); err == nil {
		t.Fatal("a volume ID shaped like a path")
	}
}

// A VM's restore writes every disk of the new VM, in the backup's order: its root disk, then each volume.
func TestVMRestoreJobWritesEveryDisk(t *testing.T) {
	m, client := testMover(targetClaim("platform-web2-rootdisk", "uid-1"), targetClaim("platform-data-web2-1a2b3c-volume", "uid-2"))
	b := domain.Backup{ID: "platform-vbk-1a2b3c", ProjectID: "platform", Kind: domain.BackupKindVM, SourceID: "platform-web", SizeBytes: 12 << 30}
	vm := domain.VirtualMachine{ID: "platform-web2", RootDiskBytes: 10 << 30}
	volumes := []domain.Volume{{ID: "platform-data-web2-1a2b3c", SizeBytes: 2 << 30}}
	name, err := m.StartVMRestore(context.Background(), b, vm, volumes, "store-a")
	if err != nil {
		t.Fatal(err)
	}
	if name != MoverJobName("restorevm", vm.ID) {
		t.Fatalf("name %s", name)
	}
	job, err := client.BatchV1().Jobs("fjord-vms").Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	c := pod.Containers[0]
	if got := strings.Join(c.Command, " "); !strings.HasPrefix(got, "/fjord-mover restore --store /store --target /target-0/disk.img,/target-1/disk.img --target-bytes 10737418240,2147483648 ") {
		t.Fatalf("command %s", got)
	}
	claims := map[string]*corev1.PersistentVolumeClaimVolumeSource{}
	for _, v := range pod.Volumes {
		claims[v.Name] = v.PersistentVolumeClaim
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, mt := range c.VolumeMounts {
		mounts[strings.TrimPrefix(mt.MountPath, "/")] = mt
	}
	for i, want := range []string{"platform-web2-rootdisk", "platform-data-web2-1a2b3c-volume"} {
		target := fmt.Sprintf("target-%d", i)
		if claims[target] == nil || claims[target].ClaimName != want || claims[target].ReadOnly || mounts[target].ReadOnly || mounts[target].MountPath != "/"+target {
			t.Fatalf("%s: %+v %+v", target, claims[target], mounts[target])
		}
	}
	if !mounts["store"].ReadOnly || mounts["store"].SubPath != "platform/platform-vbk-1a2b3c" || len(mounts) != 4 {
		t.Fatalf("mounts %+v", mounts)
	}
	if _, err := m.StartVMRestore(context.Background(), b, domain.VirtualMachine{ID: "../x"}, volumes, "store-a"); err == nil {
		t.Fatal("a VM ID shaped like a path")
	}
}

// targetClaim is a disk's claim as the cluster has it, with the UID that tells it from an earlier claim of its name.
func targetClaim(name, uid string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "fjord-vms", UID: types.UID(uid)}}
}

// A Job of the name left from another backup, as after the database was put back, is not taken: it goes, and once it
// is gone the work's own is made.
func TestAJobOfAnotherBackupIsReplaced(t *testing.T) {
	v := domain.Volume{ID: "platform-new-112233", ProjectID: "platform"}
	m, client := testMover(targetClaim(VolumeClaimName(v.ID, 0), "uid-1"))
	ctx := context.Background()
	other := testBackup
	other.ID = "platform-bk-ffffff"
	name := MoverJobName("restore", v.ID)
	if _, err := m.StartRestore(ctx, other, v, "store-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartRestore(ctx, testBackup, v, "store-a"); !errors.Is(err, ErrOldJobGoing) {
		t.Fatalf("a Job for another backup: %v", err)
	}
	if _, err := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the other backup's Job is still there: %v", err)
	}
	if _, err := m.StartRestore(ctx, testBackup, v, "store-a"); err != nil {
		t.Fatal(err)
	}
	job, _ := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
	if job.Annotations["fjord-cloud.io/backup-id"] != testBackup.ID {
		t.Fatalf("the Job made: %v", job.Annotations)
	}
	// The same work asked for again takes its own Job.
	if _, err := m.StartRestore(ctx, testBackup, v, "store-a"); err != nil {
		t.Fatalf("its own Job: %v", err)
	}
	// But not while it is being deleted: it is on its way out, and a new one is made once it is gone.
	job, _ = client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
	now := metav1.Now()
	job.DeletionTimestamp = &now
	client.BatchV1().Jobs("fjord-vms").Update(ctx, job, metav1.UpdateOptions{})
	if _, err := m.StartRestore(ctx, testBackup, v, "store-a"); !errors.Is(err, ErrOldJobGoing) {
		t.Fatalf("a Job being deleted was taken: %v", err)
	}
}

// The Job start finds of another backup is deleted only as it was read: one made again under the name in between is
// not taken with it.
func TestAnOldJobIsDeletedAsItWasRead(t *testing.T) {
	v := domain.Volume{ID: "platform-new-112233", ProjectID: "platform"}
	m, client := testMover(targetClaim(VolumeClaimName(v.ID, 0), "uid-1"))
	ctx := context.Background()
	other := testBackup
	other.ID = "platform-bk-ffffff"
	name, err := m.StartRestore(ctx, other, v, "store-a")
	if err != nil {
		t.Fatal(err)
	}
	job, _ := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
	job.UID = "job-uid-1"
	client.BatchV1().Jobs("fjord-vms").Update(ctx, job, metav1.UpdateOptions{})
	var asked []types.UID
	client.PrependReactor("delete", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if p := a.(k8stesting.DeleteActionImpl).GetDeleteOptions().Preconditions; p != nil && p.UID != nil {
			asked = append(asked, *p.UID)
		}
		return false, nil, nil
	})
	if _, err := m.StartRestore(ctx, testBackup, v, "store-a"); !errors.Is(err, ErrOldJobGoing) {
		t.Fatalf("the other backup's Job: %v", err)
	}
	if len(asked) != 1 || asked[0] != "job-uid-1" {
		t.Fatalf("deleted with %v, not the UID compared", asked)
	}
}

// A Job that filled an earlier disk of the same name from the same backup, and succeeded, is not taken for the new,
// blank one: the new disk would be told filled while empty.
func TestAJobOfAnEarlierDiskIsNotTaken(t *testing.T) {
	vm := domain.VirtualMachine{ID: "platform-db2", RootDiskBytes: 10 << 30}
	v := domain.Volume{ID: "platform-data-db2-1a2b3c", SizeBytes: 1 << 30}
	root, data := RootDiskName(vm.ID, 0), VolumeClaimName(v.ID, 0)
	m, client := testMover(targetClaim(root, "root-1"), targetClaim(data, "data-1"))
	ctx := context.Background()
	jobs := client.BatchV1().Jobs("fjord-vms")
	name, err := m.StartVMRestore(ctx, testBackup, vm, []domain.Volume{v}, "store-a")
	if err != nil {
		t.Fatal(err)
	}
	job, _ := jobs.Get(ctx, name, metav1.GetOptions{})
	if got := job.Annotations["fjord-cloud.io/target-uids"]; got != "root-1,data-1" {
		t.Fatalf("its disks' UIDs: %q", got)
	}
	job.Status.Succeeded = 1
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	if _, err := jobs.UpdateStatus(ctx, job, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	// The VM is made again: its root disk is a new claim of the same name.
	claims := client.CoreV1().PersistentVolumeClaims("fjord-vms")
	if err := claims.Delete(ctx, root, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := claims.Create(ctx, targetClaim(root, "root-2"), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.StartVMRestore(ctx, testBackup, vm, []domain.Volume{v}, "store-a"); !errors.Is(err, ErrOldJobGoing) {
		t.Fatalf("the earlier disk's Job: %v", err)
	}
	if _, err := m.StartVMRestore(ctx, testBackup, vm, []domain.Volume{v}, "store-a"); err != nil {
		t.Fatal(err)
	}
	job, _ = jobs.Get(ctx, name, metav1.GetOptions{})
	if job.Annotations["fjord-cloud.io/target-uids"] != "root-2,data-1" || job.Status.Succeeded != 0 {
		t.Fatalf("the Job now: %v, succeeded %d", job.Annotations, job.Status.Succeeded)
	}
	if s, err := m.State(ctx, name); err != nil || s.Done {
		t.Fatalf("the new Job is told done: %+v %v", s, err)
	}
}

// A Job is not made for a disk whose claim cannot be read: what it would fill is not known.
func TestNoJobForADiskNotRead(t *testing.T) {
	m, client := testMover()
	v := domain.Volume{ID: "platform-new-112233", ProjectID: "platform"}
	if _, err := m.StartRestore(context.Background(), testBackup, v, "store-a"); err == nil {
		t.Fatal("started without its disk's claim")
	}
	if list, _ := client.BatchV1().Jobs("fjord-vms").List(context.Background(), metav1.ListOptions{}); len(list.Items) != 0 {
		t.Fatalf("a Job was made: %d", len(list.Items))
	}
}

// Remove takes the Job of the name whatever backup it was made for: work given up holds a VM that may then start, so
// nothing may still write its disks.
func TestRemoveTakesAJobOfAnyBackup(t *testing.T) {
	v := domain.Volume{ID: "platform-new-112233", ProjectID: "platform"}
	m, client := testMover(targetClaim(VolumeClaimName(v.ID, 0), "uid-1"))
	ctx := context.Background()
	other := testBackup
	other.ID = "platform-bk-ffffff"
	name, err := m.StartRestore(ctx, other, v, "store-a")
	if err != nil {
		t.Fatal(err)
	}
	job, _ := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
	job.UID = "job-uid-1"
	client.BatchV1().Jobs("fjord-vms").Update(ctx, job, metav1.UpdateOptions{})
	// It deletes only the Job it read: one made again in between under the name is not taken with it.
	var asked *types.UID
	client.PrependReactor("delete", "jobs", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if p := a.(k8stesting.DeleteActionImpl).GetDeleteOptions().Preconditions; p != nil {
			asked = p.UID
		}
		return false, nil, nil
	})
	if gone, err := m.Remove(ctx, name); err != nil || !gone {
		t.Fatalf("remove: %v %v", gone, err)
	}
	if asked == nil || *asked != "job-uid-1" {
		t.Fatalf("deleted without the UID it read: %v", asked)
	}
	if _, err := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the Job is still there: %v", err)
	}
}

// A pod of the mover takes each claim as one volume. A node mounts a claim once for a pod, so a claim taken as two
// volumes, one writable and one read-only, is mounted as one of them, which one not being sure, and a copy that is to
// write the store may find it read-only. Read-only parts of a claim are read-only mounts of its one volume, and the
// volume is read-only only when every mount of it is.
func TestAMoverPodTakesEachClaimOnce(t *testing.T) {
	m, client := testMover(targetClaim("platform-new-112233-volume", "uid-1"), targetClaim("platform-web2-rootdisk", "uid-2"),
		targetClaim("platform-data-web2-1a2b3c-volume", "uid-3"))
	ctx := context.Background()
	vmBackup := domain.Backup{ID: "platform-vbk-1a2b3c", ProjectID: "platform", Kind: domain.BackupKindVM, SourceID: "platform-web",
		SizeBytes: 12 << 30, Parts: []domain.BackupPart{
			{Kind: domain.BackupPartRootDisk, Name: "web", SizeBytes: 10 << 30, DiskGeneration: 1},
			{Kind: domain.BackupPartVolume, VolumeID: "platform-data-9f8e7d", Name: "data", SizeBytes: 2 << 30}}}
	start := map[string]func() (string, error){
		"volume backup": func() (string, error) { return m.StartBackup(ctx, testBackup, 20, "store-a") },
		"VM backup":     func() (string, error) { return m.StartBackup(ctx, vmBackup, 20, "store-a") },
		"restore": func() (string, error) {
			return m.StartRestore(ctx, testBackup, domain.Volume{ID: "platform-new-112233", ProjectID: "platform", SizeBytes: 10 << 30}, "store-a")
		},
		"VM restore": func() (string, error) {
			return m.StartVMRestore(ctx, vmBackup, domain.VirtualMachine{ID: "platform-web2", RootDiskBytes: 10 << 30},
				[]domain.Volume{{ID: "platform-data-web2-1a2b3c", SizeBytes: 2 << 30}}, "store-a")
		},
		"delete": func() (string, error) { return m.StartDelete(ctx, testBackup, "store-a") },
		"check":  func() (string, error) { return m.StartCheck(ctx, false) },
		"mark":   func() (string, error) { return m.StartCheck(ctx, true) },
	}
	for what, run := range start {
		name, err := run()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		job, err := client.BatchV1().Jobs("fjord-vms").Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		pod := job.Spec.Template.Spec
		volumes := map[string]*corev1.PersistentVolumeClaimVolumeSource{}
		taken := map[string]string{}
		for _, v := range pod.Volumes {
			c := v.PersistentVolumeClaim
			if other, twice := taken[c.ClaimName]; twice {
				t.Errorf("%s: claim %s is both volume %s and %s", what, c.ClaimName, other, v.Name)
			}
			taken[c.ClaimName], volumes[v.Name] = v.Name, c
		}
		writes := map[string]bool{}
		for _, mt := range pod.Containers[0].VolumeMounts {
			if volumes[mt.Name] == nil {
				t.Fatalf("%s: mount %s of no volume", what, mt.MountPath)
			}
			writes[mt.Name] = writes[mt.Name] || !mt.ReadOnly
		}
		for name, c := range volumes {
			if c.ReadOnly == writes[name] {
				t.Errorf("%s: volume %s read-only %t, written through a mount %t", what, name, c.ReadOnly, writes[name])
			}
		}
	}
}

// A pod that never starts says why it waits, a word Kubernetes picks; its message, which may name a node or a path,
// stays out.
func TestJobStateTellsWhyItsPodWaits(t *testing.T) {
	m, client := testMover()
	ctx := context.Background()
	name, _ := m.StartBackup(ctx, testBackup, 20, "store-a")
	pod := moverPod(name, corev1.PodPending)
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "mover", State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
		Reason: "CreateContainerConfigError", Message: `failed to create subPath directory for volumeMount "store" on 10.9.8.7`}}}}
	client.CoreV1().Pods("fjord-vms").Create(ctx, pod, metav1.CreateOptions{})
	s, err := m.State(ctx, name)
	if err != nil || s.Failed || s.Waiting != "CreateContainerConfigError" {
		t.Fatalf("%+v %v", s, err)
	}
}

// A pod no node takes says so: it has no container to wait, only its scheduling condition.
func TestJobStateTellsAPodNoNodeTakes(t *testing.T) {
	m, client := testMover()
	ctx := context.Background()
	name, _ := m.StartBackup(ctx, testBackup, 20, "store-a")
	pod := moverPod(name, corev1.PodPending)
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Reason: "Unschedulable",
		Message: "0/3 nodes are available: 1 node(s) had untolerated taint {node-role.kubernetes.io/control-plane: }"}}
	client.CoreV1().Pods("fjord-vms").Create(ctx, pod, metav1.CreateOptions{})
	if s, err := m.State(ctx, name); err != nil || s.Waiting != "Unschedulable" {
		t.Fatalf("%+v %v", s, err)
	}
}

// Whether the store is on the disks' storage is told without a disk: from the NFS server of their storage class.
func TestDisksStorage(t *testing.T) {
	ctx := context.Background()
	class := func(provisioner, server string) runtime.Object {
		return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "disks"}, Provisioner: provisioner,
			Parameters: map[string]string{"server": server, "share": "/export"}}
	}
	store := []runtime.Object{nfsPV("pv-s", "10.0.0.5", "/backup"), boundClaim("fjord-backups", "pv-s")}
	for name, c := range map[string]struct {
		objects []runtime.Object
		want    string
	}{
		"same":         {append([]runtime.Object{class("nfs.csi.k8s.io", "10.0.0.5")}, store...), StoreSameStorage},
		"other server": {append([]runtime.Object{class("nfs.csi.k8s.io", "10.0.0.6")}, store...), StoreOtherStorage},
		"not nfs":      {append([]runtime.Object{class("rbd.csi.ceph.com", "")}, store...), StoreStorageUnknown},
		"no class":     {store, StoreStorageUnknown},
		"no store":     {[]runtime.Object{class("nfs.csi.k8s.io", "10.0.0.5")}, StoreStorageUnknown},
	} {
		m, _ := testMover(c.objects...)
		m.settings.DiskStorageClass = "disks"
		got, why := m.DisksStorage(ctx)
		if got != c.want || (why == "") != (c.want != StoreStorageUnknown) || strings.Contains(why, "10.0.0") {
			t.Errorf("%s: %s (%q), want %s", name, got, why, c.want)
		}
	}
	m, _ := testMover(append([]runtime.Object{class("nfs.csi.k8s.io", "10.0.0.5")}, store...)...)
	if got, _ := m.DisksStorage(ctx); got != StoreStorageUnknown {
		t.Errorf("no class named: %s", got)
	}
}

// Why the store's storage cannot be told says what is the matter with it, not that the cluster did not answer.
func TestDisksStorageSaysWhy(t *testing.T) {
	ctx := context.Background()
	class := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "disks"}, Provisioner: "nfs.csi.k8s.io",
		Parameters: map[string]string{"server": "10.0.0.5", "share": "/export"}}
	for name, c := range map[string]struct {
		objects []runtime.Object
		want    string
	}{
		"store not bound": {[]runtime.Object{class, boundClaim("fjord-backups", "")}, "not bound"},
		"store not nfs": {[]runtime.Object{class, &corev1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-s"}},
			boundClaim("fjord-backups", "pv-s")}, "not on NFS"},
		"no store":      {[]runtime.Object{class}, "not there"},
		"store pv gone": {[]runtime.Object{class, boundClaim("fjord-backups", "pv-s")}, "not there"},
	} {
		m, _ := testMover(c.objects...)
		m.settings.DiskStorageClass = "disks"
		if _, why := m.DisksStorage(ctx); !strings.Contains(why, c.want) || strings.Contains(why, "did not answer") || strings.Contains(why, "pv-s") {
			t.Errorf("%s: %q, want it to say %q", name, why, c.want)
		}
	}
}
