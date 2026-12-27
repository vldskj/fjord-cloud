package kubevirt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// What is known of the storage of the backup store, against that of the disks.
const (
	StoreSameStorage    = "same"
	StoreOtherStorage   = "other"
	StoreStorageUnknown = "unknown"
)

// moverUID is the user the mover runs as: the one CDI writes disks as (QEMU's), so the files it makes are the same.
const moverUID = 107

// MoverSettings are how the mover's pods run.
type MoverSettings struct {
	// Image holds /fjord-mover: the API's own.
	Image string
	// StoreClaim is the PVC of the backup store, in the namespace of the disks.
	StoreClaim string
	// ReadMiBps limits how fast a disk or a backup is read.
	ReadMiBps int64
	// AvoidControlPlane keeps the pods off control-plane nodes, whose etcd shares their disk.
	AvoidControlPlane bool
}

// MoverJobs starts the mover's Jobs, one for each piece of work, and reads them.
type MoverJobs struct {
	namespace string
	client    kubernetes.Interface
	settings  MoverSettings
	// logs reads the end of a pod's log; tests replace it.
	logs func(ctx context.Context, pod string) (string, error)
}

func NewMoverJobs(namespace string, client kubernetes.Interface, settings MoverSettings) *MoverJobs {
	m := &MoverJobs{namespace: namespace, client: client, settings: settings}
	m.logs = m.readLog
	return m
}

// MoverJobName names the Job of a piece of work, by its kind and the ID the line keeps for it; IDs can be longer than a
// name may be, so it is a hash.
func MoverJobName(kind string, id string) string {
	sum := sha256.Sum256([]byte(kind + "/" + id))
	return "fjord-mover-" + kind + "-" + hex.EncodeToString(sum[:])[:16]
}

// backupFolder is the backup's own folder in the store, made of IDs only.
func backupFolder(b domain.Backup) string {
	return b.ProjectID + "/" + b.ID
}

type moverMount struct {
	name, claim, path, subPath string
	readOnly                   bool
}

func (m *MoverJobs) job(name string, kind string, b domain.Backup, deadline int64, args []string, mounts ...moverMount) *batchv1.Job {
	labels := map[string]string{"app.kubernetes.io/name": "fjord-mover", "app.kubernetes.io/managed-by": "fjord", "fjord-cloud.io/mover": kind}
	no, yes, never := false, true, int32(0)
	uid := int64(moverUID)
	var volumes []corev1.Volume
	var volumeMounts []corev1.VolumeMount
	for _, mt := range mounts {
		volumes = append(volumes, corev1.Volume{Name: mt.name, VolumeSource: corev1.VolumeSource{
			PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: mt.claim, ReadOnly: mt.readOnly}}})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{Name: mt.name, MountPath: mt.path, SubPath: mt.subPath, ReadOnly: mt.readOnly})
	}
	pod := corev1.PodSpec{
		RestartPolicy:                corev1.RestartPolicyNever,
		AutomountServiceAccountToken: &no,
		EnableServiceLinks:           &no,
		SecurityContext: &corev1.PodSecurityContext{RunAsUser: &uid, RunAsGroup: &uid, FSGroup: &uid, RunAsNonRoot: &yes,
			SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault}},
		Containers: []corev1.Container{{
			Name:    "mover",
			Image:   m.settings.Image,
			Command: append([]string{"/fjord-mover", kind}, args...),
			SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &no, ReadOnlyRootFilesystem: &yes,
				Capabilities: &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("100m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
				Limits:   corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("256Mi")},
			},
			VolumeMounts: volumeMounts,
		}},
		Volumes: volumes,
	}
	if m.settings.AvoidControlPlane {
		pod.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{
				{Key: "node-role.kubernetes.io/control-plane", Operator: corev1.NodeSelectorOpDoesNotExist}}}}}}}
	}
	annotations := map[string]string{}
	if b.ID != "" {
		annotations["fjord-cloud.io/backup-id"] = b.ID
	}
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: m.namespace, Labels: labels, Annotations: annotations},
		Spec: batchv1.JobSpec{
			// A second try could find a half-written disk; a failure is told, and the work is asked for again.
			BackoffLimit:          &never,
			ActiveDeadlineSeconds: &deadline,
			Template:              corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Labels: labels}, Spec: pod},
		},
	}
}

// deadline is three times the time the disk takes at the read rate, and half an hour more.
func (m *MoverJobs) deadline(size int64) int64 {
	rate := m.settings.ReadMiBps << 20
	if rate <= 0 {
		rate = 40 << 20
	}
	return size/rate*3 + 1800
}

func (m *MoverJobs) start(ctx context.Context, job *batchv1.Job) (string, error) {
	_, err := m.client.BatchV1().Jobs(m.namespace).Create(ctx, job, metav1.CreateOptions{})
	if apierrors.IsAlreadyExists(err) {
		return job.Name, nil
	}
	return job.Name, err
}

func (m *MoverJobs) rate() string { return strconv.FormatInt(m.settings.ReadMiBps, 10) }

// StartBackup starts the Job that copies a volume's disk into the backup's folder, keeping reservePercent of the store
// free.
func (m *MoverJobs) StartBackup(ctx context.Context, b domain.Backup, reservePercent int64) (string, error) {
	name := MoverJobName("backup", b.ID)
	return m.start(ctx, m.job(name, "backup", b, m.deadline(b.SizeBytes),
		[]string{"--source", "/source/disk.img", "--store", "/store", "--read-mibps", m.rate(), "--reserve-percent", strconv.FormatInt(reservePercent, 10)},
		moverMount{name: "source", claim: VolumeClaimName(b.SourceID, b.SourceDiskGeneration), path: "/source", readOnly: true},
		moverMount{name: "store", claim: m.settings.StoreClaim, path: "/store", subPath: backupFolder(b)}))
}

// StartRestore starts the Job that fills a new volume's blank disk from a backup.
func (m *MoverJobs) StartRestore(ctx context.Context, b domain.Backup, v domain.Volume) (string, error) {
	name := MoverJobName("restore", v.ID)
	return m.start(ctx, m.job(name, "restore", b, m.deadline(b.SizeBytes),
		[]string{"--store", "/store", "--target", "/target/disk.img", "--read-mibps", m.rate()},
		moverMount{name: "store", claim: m.settings.StoreClaim, path: "/store", subPath: backupFolder(b), readOnly: true},
		moverMount{name: "target", claim: VolumeClaimName(v.ID, v.DiskGeneration), path: "/target"}))
}

// StartDelete starts the Job that empties a backup's folder.
func (m *MoverJobs) StartDelete(ctx context.Context, b domain.Backup) (string, error) {
	name := MoverJobName("delete", b.ID)
	return m.start(ctx, m.job(name, "delete", b, 1800, []string{"--store", "/store"},
		moverMount{name: "store", claim: m.settings.StoreClaim, path: "/store", subPath: backupFolder(b)}))
}

// StartCheck starts the Job that reads the store's mark, its room and which backups are there; with mark it may write
// the mark, and so has the store writable.
func (m *MoverJobs) StartCheck(ctx context.Context, mark bool) (string, error) {
	kind, args := "check", []string{"--store", "/store"}
	if mark {
		args = append(args, "--mark")
	}
	return m.start(ctx, m.job(MoverJobName(kind, checkID(mark)), kind, domain.Backup{}, 600, args,
		moverMount{name: "store", claim: m.settings.StoreClaim, path: "/store", readOnly: !mark}))
}

// checkID is the ID the line keeps for a check: whether it may mark the store.
func checkID(mark bool) string {
	if mark {
		return "mark"
	}
	return "read"
}

// MoverState is what a Job says.
type MoverState struct {
	// Gone is true when neither the Job nor its pod is there.
	Gone bool
	// Done and Failed tell how it ended; both are false while it runs.
	Done, Failed bool
	// Progress is the last "progress" its pod wrote.
	Progress int64
	// Result is the JSON of its last "result" line, Message why it failed.
	Result, Message string
}

func (m *MoverJobs) pods(ctx context.Context, job string) ([]corev1.Pod, error) {
	list, err := m.client.CoreV1().Pods(m.namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// State reads a Job and the end of its pod's log.
func (m *MoverJobs) State(ctx context.Context, name string) (MoverState, error) {
	var s MoverState
	job, err := m.client.BatchV1().Jobs(m.namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		pods, err := m.pods(ctx, name)
		s.Gone = err == nil && len(pods) == 0
		return s, err
	}
	if err != nil {
		return s, err
	}
	s.Done = job.Status.Succeeded > 0
	for _, c := range job.Status.Conditions {
		if c.Type == batchv1.JobFailed && c.Status == corev1.ConditionTrue {
			s.Failed, s.Message = true, strings.TrimSpace(c.Reason+": "+c.Message)
		}
	}
	if job.Status.Failed > 0 && !s.Failed {
		s.Failed, s.Message = true, "the mover's pod failed"
	}
	pods, err := m.pods(ctx, name)
	if err != nil {
		return s, err
	}
	for _, p := range pods {
		if p.Status.Phase == corev1.PodPending {
			continue
		}
		log, err := m.logs(ctx, p.Name)
		if err != nil {
			return s, err
		}
		for _, line := range strings.Split(log, "\n") {
			switch {
			case strings.HasPrefix(line, "progress "):
				if n, err := strconv.ParseInt(strings.TrimPrefix(line, "progress "), 10, 64); err == nil {
					s.Progress = n
				}
			case strings.HasPrefix(line, "result "):
				s.Result = strings.TrimPrefix(line, "result ")
			case strings.HasPrefix(line, "error ") && s.Failed:
				s.Message = strings.TrimPrefix(line, "error ")
			}
		}
	}
	return s, nil
}

func (m *MoverJobs) readLog(ctx context.Context, pod string) (string, error) {
	tail, limit := int64(50), int64(64<<10)
	stream, err := m.client.CoreV1().Pods(m.namespace).GetLogs(pod, &corev1.PodLogOptions{TailLines: &tail, LimitBytes: &limit}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer stream.Close()
	b, err := io.ReadAll(io.LimitReader(stream, limit))
	return string(b), err
}

// Remove asks for a Job to go with its pod, and says whether both are gone. It does not wait: a pod that does not stop,
// as on an NFS server that does not answer, keeps it from being gone, and the caller asks again later.
func (m *MoverJobs) Remove(ctx context.Context, name string) (bool, error) {
	foreground := metav1.DeletePropagationForeground
	err := m.client.BatchV1().Jobs(m.namespace).Delete(ctx, name, metav1.DeleteOptions{PropagationPolicy: &foreground})
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	if _, err := m.client.BatchV1().Jobs(m.namespace).Get(ctx, name, metav1.GetOptions{}); err == nil {
		return false, nil
	} else if !apierrors.IsNotFound(err) {
		return false, err
	}
	pods, err := m.pods(ctx, name)
	return err == nil && len(pods) == 0, err
}

// nfsServer is the NFS server of a claim's volume, or an error when it is not an NFS CSI volume bound to one.
func (m *MoverJobs) nfsServer(ctx context.Context, claim string) (string, error) {
	pvc, err := m.client.CoreV1().PersistentVolumeClaims(m.namespace).Get(ctx, claim, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if pvc.Spec.VolumeName == "" {
		return "", errors.New("not bound")
	}
	pv, err := m.client.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != "nfs.csi.k8s.io" || pv.Spec.CSI.VolumeAttributes["server"] == "" {
		return "", fmt.Errorf("volume %s is not on NFS", pv.Name)
	}
	return pv.Spec.CSI.VolumeAttributes["server"], nil
}

// StoreStorage says whether the backup store is on the storage of the disk of diskClaim: the same NFS server, another
// one, or not known. The servers are compared only, never told.
func (m *MoverJobs) StoreStorage(ctx context.Context, diskClaim string) string {
	store, err := m.nfsServer(ctx, m.settings.StoreClaim)
	if err != nil {
		return StoreStorageUnknown
	}
	disk, err := m.nfsServer(ctx, diskClaim)
	if err != nil {
		return StoreStorageUnknown
	}
	if store == disk {
		return StoreSameStorage
	}
	return StoreOtherStorage
}

// CheckResult is what a check of the store found, as the mover writes it.
type CheckResult struct {
	StoreID    string   `json:"storeId"`
	Present    []string `json:"present"`
	FreeBytes  int64    `json:"freeBytes"`
	TotalBytes int64    `json:"totalBytes"`
}

// NewKubernetesMoverJobs builds MoverJobs from a kubeconfig, or in-cluster config when empty; read only while the API is.
func NewKubernetesMoverJobs(namespace string, kubeconfigPath string, settings MoverSettings) (*MoverJobs, error) {
	cfg, err := buildRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	client, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return NewMoverJobs(namespace, client, settings), nil
}
