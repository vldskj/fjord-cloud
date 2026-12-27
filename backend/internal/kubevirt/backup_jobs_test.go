package kubevirt

import (
	"context"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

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
	name, err := m.StartBackup(context.Background(), testBackup, 20)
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
	if got := strings.Join(c.Command, " "); got != "/fjord-mover backup --source /source/disk.img --store /store --read-mibps 40 --reserve-percent 20" {
		t.Fatalf("command %s", got)
	}
	mounts := map[string]corev1.VolumeMount{}
	for _, vm := range c.VolumeMounts {
		mounts[vm.Name] = vm
	}
	if len(mounts) != 2 || !mounts["source"].ReadOnly || mounts["source"].MountPath != "/source" ||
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
	m, client := testMover()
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
			mounts[vm.Name] = vm
		}
		claims := map[string]string{}
		for _, v := range job.Spec.Template.Spec.Volumes {
			claims[v.Name] = v.PersistentVolumeClaim.ClaimName
		}
		return strings.Join(c.Command, " "), mounts, claims
	}
	v := domain.Volume{ID: "platform-new-112233", ProjectID: "platform", SizeBytes: 10 << 30}
	name, err := m.StartRestore(ctx, testBackup, v)
	if err != nil {
		t.Fatal(err)
	}
	cmd, mounts, claims := mountsOf(name)
	if cmd != "/fjord-mover restore --store /store --target /target/disk.img --read-mibps 40" || !mounts["store"].ReadOnly ||
		mounts["store"].SubPath != "platform/platform-bk-1a2b3c" || mounts["target"].ReadOnly || claims["target"] != "platform-new-112233-volume" {
		t.Fatalf("restore %s %+v %+v", cmd, mounts, claims)
	}
	name, err = m.StartDelete(ctx, testBackup)
	if err != nil {
		t.Fatal(err)
	}
	cmd, mounts, claims = mountsOf(name)
	if cmd != "/fjord-mover delete --store /store" || len(mounts) != 1 || mounts["store"].ReadOnly || mounts["store"].SubPath != "platform/platform-bk-1a2b3c" {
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
	a, err := m.StartBackup(ctx, testBackup, 20)
	if err != nil {
		t.Fatal(err)
	}
	b, err := m.StartBackup(ctx, testBackup, 20)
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
	name, _ := m.StartBackup(ctx, testBackup, 20)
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
