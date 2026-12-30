package kubevirt

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"regexp"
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
	// DiskStorageClass is the storage class of the disks, by which the store is compared without a disk.
	DiskStorageClass string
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

// safeID is what an ID must look like to name a folder: never empty, never a path.
var safeID = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// backupFolder is the backup's own folder in the store, made of IDs only. An empty or odd ID is refused: the folder
// would then be the project's, or the whole store.
func backupFolder(b domain.Backup) (string, error) {
	if !safeID.MatchString(b.ProjectID) || !safeID.MatchString(b.ID) {
		return "", fmt.Errorf("backup %q of project %q cannot name a folder", b.ID, b.ProjectID)
	}
	return b.ProjectID + "/" + b.ID, nil
}

// markArgs and markMount let a copy check, before it touches anything, that the store carries the mark of storeID,
// the store the database knows.
func (m *MoverJobs) markArgs(storeID string) ([]string, moverMount, error) {
	if !safeID.MatchString(storeID) {
		return nil, moverMount{}, errors.New("the backup store's mark is not known")
	}
	return []string{"--mark-dir", "/mark", "--store-id", storeID},
		moverMount{name: "mark", claim: m.settings.StoreClaim, path: "/mark", subPath: ".fjord-store", readOnly: true}, nil
}

type moverMount struct {
	name, claim, path, subPath string
	readOnly                   bool
}

func (m *MoverJobs) job(name string, kind string, b domain.Backup, deadline int64, args []string, mounts ...moverMount) *batchv1.Job {
	labels := map[string]string{"app.kubernetes.io/name": "fjord-mover", "app.kubernetes.io/managed-by": "fjord", "fjord-cloud.io/mover": kind}
	no, yes, never := false, true, int32(0)
	uid := int64(moverUID)
	// Each claim is one volume, named after its first mount. A node mounts a claim once for a pod, so a claim taken as
	// a writable volume and a read-only one is mounted as only one of them, read-only maybe, and a copy that is to write
	// the store cannot. A part only read is a read-only mount; the volume is read-only when every mount of it is.
	var volumes []corev1.Volume
	var volumeMounts []corev1.VolumeMount
	of := map[string]int{}
	for _, mt := range mounts {
		i, ok := of[mt.claim]
		if !ok {
			i, of[mt.claim] = len(volumes), len(volumes)
			volumes = append(volumes, corev1.Volume{Name: mt.name, VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: mt.claim, ReadOnly: true}}})
		}
		if !mt.readOnly {
			volumes[i].PersistentVolumeClaim.ReadOnly = false
		}
		volumeMounts = append(volumeMounts, corev1.VolumeMount{Name: volumes[i].Name, MountPath: mt.path, SubPath: mt.subPath, ReadOnly: mt.readOnly})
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
		annotations[backupIDMark] = b.ID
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

// backupIDMark names the backup a mover Job was made for; a check of the store has none.
const backupIDMark = "fjord-cloud.io/backup-id"

// targetUIDsMark names, on a Job that fills disks, the UIDs of their claims: a claim made again under the same name is
// another disk, which a Job made for the earlier one did not fill.
const targetUIDsMark = "fjord-cloud.io/target-uids"

// ErrOldJobGoing is returned while a Job of the name made for other work, or for an earlier disk, is taken away.
var ErrOldJobGoing = errors.New("an earlier mover Job of this name is being removed")

// start makes the Job, or takes the one of its name already there when it was made for the same backup and the same
// disks. Any other, as one left after the database was put back or one that filled an earlier disk of the name, is
// taken away instead, and the work is asked for again once it is gone: what it tells would be written down for this
// work, and it may still be writing.
func (m *MoverJobs) start(ctx context.Context, job *batchv1.Job) (string, error) {
	_, err := m.client.BatchV1().Jobs(m.namespace).Create(ctx, job, metav1.CreateOptions{})
	if !apierrors.IsAlreadyExists(err) {
		return job.Name, err
	}
	there, err := m.client.BatchV1().Jobs(m.namespace).Get(ctx, job.Name, metav1.GetOptions{})
	if err != nil {
		return job.Name, err
	}
	if there.DeletionTimestamp == nil && there.Annotations[backupIDMark] == job.Annotations[backupIDMark] &&
		there.Annotations[targetUIDsMark] == job.Annotations[targetUIDsMark] {
		return job.Name, nil
	}
	log.Printf("mover Job %s was made for backup %q and disks %q, not %q and %q; removing it", job.Name,
		there.Annotations[backupIDMark], there.Annotations[targetUIDsMark], job.Annotations[backupIDMark], job.Annotations[targetUIDsMark])
	// Only the Job compared: one made again under the name since is not taken with it.
	if _, err := m.remove(ctx, job.Name, there); err != nil {
		return job.Name, err
	}
	return job.Name, ErrOldJobGoing
}

// filling marks a Job with the UIDs of the claims it fills, and refuses when one cannot be read.
func (m *MoverJobs) filling(ctx context.Context, job *batchv1.Job, claims ...string) (*batchv1.Job, error) {
	uids := make([]string, len(claims))
	for i, name := range claims {
		claim, err := m.client.CoreV1().PersistentVolumeClaims(m.namespace).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return nil, fmt.Errorf("read the claim %s: %w", name, err)
		}
		if claim.UID == "" {
			return nil, fmt.Errorf("the claim %s has no UID", name)
		}
		uids[i] = string(claim.UID)
	}
	job.Annotations[targetUIDsMark] = strings.Join(uids, ",")
	return job, nil
}

func (m *MoverJobs) rate() string { return strconv.FormatInt(m.settings.ReadMiBps, 10) }

// StartBackup starts the Job that copies a volume's disk into the backup's folder, keeping reservePercent of the store
// free, in the store marked storeID only.
func (m *MoverJobs) StartBackup(ctx context.Context, b domain.Backup, reservePercent int64, storeID string) (string, error) {
	folder, err := backupFolder(b)
	if err != nil {
		return "", err
	}
	args, mark, err := m.markArgs(storeID)
	if err != nil {
		return "", err
	}
	name := MoverJobName("backup", b.ID)
	sources := []moverMount{{name: "source", claim: VolumeClaimName(b.SourceID, b.SourceDiskGeneration), path: "/source", readOnly: true}}
	if b.Kind == domain.BackupKindVM {
		if sources, err = vmBackupSources(b); err != nil {
			return "", err
		}
	}
	files := make([]string, len(sources))
	for i, s := range sources {
		files[i] = s.path + "/disk.img"
	}
	mounts := append(sources, moverMount{name: "store", claim: m.settings.StoreClaim, path: "/store", subPath: folder}, mark)
	return m.start(ctx, m.job(name, "backup", b, m.deadline(b.SizeBytes),
		append([]string{"--source", strings.Join(files, ","), "--store", "/store", "--read-mibps", m.rate(), "--reserve-percent", strconv.FormatInt(reservePercent, 10)}, args...),
		mounts...))
}

// BackupSourceClaims are the claims a backup reads, in its order: a volume's disk, or a VM's root disk and volumes.
func BackupSourceClaims(b domain.Backup) ([]string, error) {
	if b.Kind != domain.BackupKindVM {
		return []string{VolumeClaimName(b.SourceID, b.SourceDiskGeneration)}, nil
	}
	sources, err := vmBackupSources(b)
	claims := make([]string, len(sources))
	for i, s := range sources {
		claims[i] = s.claim
	}
	return claims, err
}

// vmBackupSources mount each disk of a VM's backup read-only at /source-<n>, in the backup's order.
func vmBackupSources(b domain.Backup) ([]moverMount, error) {
	if len(b.Parts) == 0 || !safeID.MatchString(b.SourceID) {
		return nil, fmt.Errorf("backup %q names no disk of a virtual machine", b.ID)
	}
	var sources []moverMount
	for i, part := range b.Parts {
		var claim string
		switch {
		case part.Kind == domain.BackupPartRootDisk && i == 0:
			claim = RootDiskName(b.SourceID, part.DiskGeneration)
		case part.Kind == domain.BackupPartVolume && i > 0 && safeID.MatchString(part.VolumeID):
			claim = VolumeClaimName(part.VolumeID, part.DiskGeneration)
		default:
			return nil, fmt.Errorf("backup %q: disk %d is not one this cloud names", b.ID, i)
		}
		name := fmt.Sprintf("source-%d", i)
		sources = append(sources, moverMount{name: name, claim: claim, path: "/" + name, readOnly: true})
	}
	return sources, nil
}

// StartRestore starts the Job that fills a new volume's blank disk from a backup in the store marked storeID. It reads
// the disk three times: to see it is blank, to fill it, and to check it.
func (m *MoverJobs) StartRestore(ctx context.Context, b domain.Backup, v domain.Volume, storeID string) (string, error) {
	folder, err := backupFolder(b)
	if err != nil {
		return "", err
	}
	if !safeID.MatchString(v.ID) {
		return "", fmt.Errorf("volume %q cannot be filled", v.ID)
	}
	args, mark, err := m.markArgs(storeID)
	if err != nil {
		return "", err
	}
	name, claim := MoverJobName("restore", v.ID), VolumeClaimName(v.ID, v.DiskGeneration)
	job, err := m.filling(ctx, m.job(name, "restore", b, 3*m.deadline(b.SizeBytes),
		append([]string{"--store", "/store", "--target", "/target/disk.img", "--target-bytes", strconv.FormatInt(v.SizeBytes, 10), "--read-mibps", m.rate()}, args...),
		moverMount{name: "store", claim: m.settings.StoreClaim, path: "/store", subPath: folder, readOnly: true},
		moverMount{name: "target", claim: claim, path: "/target"}, mark), claim)
	if err != nil {
		return "", err
	}
	return m.start(ctx, job)
}

// StartVMRestore starts the Job that fills the blank disks of a VM made from a VM's backup: its root disk, then each
// of volumes, in the backup's order.
func (m *MoverJobs) StartVMRestore(ctx context.Context, b domain.Backup, vm domain.VirtualMachine, volumes []domain.Volume, storeID string) (string, error) {
	folder, err := backupFolder(b)
	if err != nil {
		return "", err
	}
	claims := []string{RootDiskName(vm.ID, vm.RootDiskGeneration)}
	ids := []string{vm.ID}
	// The size each disk's volume was asked for, which the mover makes no target larger than.
	sizes := []string{strconv.FormatInt(vm.RootDiskBytes, 10)}
	for _, v := range volumes {
		claims = append(claims, VolumeClaimName(v.ID, v.DiskGeneration))
		ids = append(ids, v.ID)
		sizes = append(sizes, strconv.FormatInt(v.SizeBytes, 10))
	}
	for _, id := range ids {
		if !safeID.MatchString(id) {
			return "", fmt.Errorf("disk of %q cannot be filled", id)
		}
	}
	args, mark, err := m.markArgs(storeID)
	if err != nil {
		return "", err
	}
	mounts := []moverMount{{name: "store", claim: m.settings.StoreClaim, path: "/store", subPath: folder, readOnly: true}}
	files := make([]string, len(claims))
	for i, claim := range claims {
		target := fmt.Sprintf("target-%d", i)
		files[i] = "/" + target + "/disk.img"
		mounts = append(mounts, moverMount{name: target, claim: claim, path: "/" + target})
	}
	name := MoverJobName("restorevm", vm.ID)
	job, err := m.filling(ctx, m.job(name, "restore", b, 3*m.deadline(b.SizeBytes),
		append([]string{"--store", "/store", "--target", strings.Join(files, ","), "--target-bytes", strings.Join(sizes, ","), "--read-mibps", m.rate()}, args...),
		append(mounts, mark)...), claims...)
	if err != nil {
		return "", err
	}
	return m.start(ctx, job)
}

// StartDelete starts the Job that empties a backup's folder in the store marked storeID.
func (m *MoverJobs) StartDelete(ctx context.Context, b domain.Backup, storeID string) (string, error) {
	folder, err := backupFolder(b)
	if err != nil {
		return "", err
	}
	args, mark, err := m.markArgs(storeID)
	if err != nil {
		return "", err
	}
	name := MoverJobName("delete", b.ID)
	return m.start(ctx, m.job(name, "delete", b, 1800, append([]string{"--store", "/store"}, args...),
		moverMount{name: "store", claim: m.settings.StoreClaim, path: "/store", subPath: folder}, mark))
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
	// Refused says why the mover would not start, when it is one the line handles apart: RefusedHasData or
	// RefusedOtherStore.
	Refused string
	// Blank says a restore found its disk blank, and may have written to it since: what is on it is then ours.
	Blank bool
	// Waiting is why a pod that has not started waits, a word Kubernetes picks such as CreateContainerConfigError.
	Waiting string
}

// The refusals the mover tells apart, on a "refused <reason>" line.
const (
	// RefusedHasData: the volume to fill holds data, and nothing was written.
	RefusedHasData = "has-data"
	// RefusedOtherStore: the store's mark is not the one the database knows, and nothing was touched.
	RefusedOtherStore = "other-store"
)

func (m *MoverJobs) pods(ctx context.Context, job string) ([]corev1.Pod, error) {
	list, err := m.client.CoreV1().Pods(m.namespace).List(ctx, metav1.ListOptions{LabelSelector: "job-name=" + job})
	if err != nil {
		return nil, err
	}
	return list.Items, nil
}

// jobReason is what a Job's failure reason looks like, a word such as DeadlineExceeded.
var jobReason = regexp.MustCompile(`^[A-Za-z]{1,64}$`)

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
			// Its reason is a word Kubernetes picks; its message may name a node, and stays in the server's log.
			s.Failed, s.Message = true, "the mover's Job failed"
			if jobReason.MatchString(c.Reason) {
				s.Message += " (" + c.Reason + ")"
			}
			log.Printf("mover Job %s failed: %s: %s", name, c.Reason, c.Message)
		}
	}
	if job.Status.Failed > 0 && !s.Failed {
		s.Failed, s.Message = true, "the mover's pod failed"
	}
	pods, err := m.pods(ctx, name)
	if err != nil {
		return s, err
	}
	var present []string
	for _, p := range pods {
		if p.Status.Phase == corev1.PodPending {
			// Its message may name a node or a path, and is not kept. One no node takes has no container yet: its
			// scheduling condition says why.
			for _, c := range p.Status.Conditions {
				if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && jobReason.MatchString(c.Reason) {
					s.Waiting = c.Reason
				}
			}
			for _, c := range p.Status.ContainerStatuses {
				if w := c.State.Waiting; w != nil && jobReason.MatchString(w.Reason) {
					s.Waiting = w.Reason
				}
			}
			continue
		}
		text, err := m.logs(ctx, p.Name)
		if err != nil {
			// A log that cannot be read does not hold the line: a Job that ended is told without it, and one that runs
			// shows no progress, which the line gives up on in time.
			if s.Failed {
				s.Message += "; its log could not be read"
			}
			log.Printf("read the log of mover pod %s: %v", p.Name, err)
			continue
		}
		for _, line := range strings.Split(text, "\n") {
			switch {
			case strings.HasPrefix(line, "progress "):
				if n, err := strconv.ParseInt(strings.TrimPrefix(line, "progress "), 10, 64); err == nil {
					s.Progress = n
				}
			case strings.HasPrefix(line, "present "):
				present = append(present, strings.TrimPrefix(line, "present "))
			case strings.HasPrefix(line, "result "):
				s.Result = strings.TrimPrefix(line, "result ")
			case line == "blank":
				s.Blank = true
			case strings.HasPrefix(line, "refused "):
				s.Refused = strings.TrimPrefix(line, "refused ")
			case strings.HasPrefix(line, "error ") && s.Failed:
				s.Message = strings.TrimPrefix(line, "error ")
			}
		}
	}
	if s.Done && s.Result != "" && strings.HasPrefix(name, "fjord-mover-check-") {
		s.Result, err = wholeCheck(s.Result, present)
		if err != nil {
			s.Done, s.Failed, s.Message, s.Result = false, true, err.Error(), ""
		}
	}
	return s, nil
}

// wholeCheck puts a check's "present" lines into its result, and fails when they are fewer than its last line counts.
func wholeCheck(result string, present []string) (string, error) {
	var c struct {
		CheckResult
		Count int `json:"count"`
	}
	if err := json.Unmarshal([]byte(result), &c); err != nil {
		return "", fmt.Errorf("the check's result could not be read: %v", err)
	}
	if len(present) != c.Count {
		return "", fmt.Errorf("the check's list was cut short: %d of %d backups read", len(present), c.Count)
	}
	c.CheckResult.Present = present
	b, err := json.Marshal(c.CheckResult)
	return string(b), err
}

func (m *MoverJobs) readLog(ctx context.Context, pod string) (string, error) {
	// The whole log: a check lists every backup on a line of its own. What is past the limit is lost, which the check's
	// count tells.
	limit := int64(16 << 20)
	stream, err := m.client.CoreV1().Pods(m.namespace).GetLogs(pod, &corev1.PodLogOptions{LimitBytes: &limit}).Stream(ctx)
	if err != nil {
		return "", err
	}
	defer stream.Close()
	b, err := io.ReadAll(io.LimitReader(stream, limit))
	return string(b), err
}

// Remove asks for the Job of the name to go with its pod, whatever backup it was made for, and says whether both are
// gone: work is given up only then, as the VM or volume it held may start, and nothing may still write its disks. It
// does not wait: a pod that does not stop, as on an NFS server that does not answer, keeps it from being gone, and the
// caller asks again later.
func (m *MoverJobs) Remove(ctx context.Context, name string) (bool, error) {
	there, err := m.client.BatchV1().Jobs(m.namespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return m.remove(ctx, name, nil)
	case err != nil:
		return false, err
	}
	return m.remove(ctx, name, there)
}

// remove deletes the Job of the name that was read, there, and only that one when it has a UID, and says whether a
// Job of the name and its pod are gone. With no Job read it only looks.
func (m *MoverJobs) remove(ctx context.Context, name string, there *batchv1.Job) (bool, error) {
	jobs := m.client.BatchV1().Jobs(m.namespace)
	if there != nil {
		foreground := metav1.DeletePropagationForeground
		options := metav1.DeleteOptions{PropagationPolicy: &foreground}
		if there.UID != "" {
			options.Preconditions = &metav1.Preconditions{UID: &there.UID}
		}
		err := jobs.Delete(ctx, name, options)
		if apierrors.IsConflict(err) {
			return false, nil // another Job of the name is there now
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return false, err
		}
	}
	if _, err := jobs.Get(ctx, name, metav1.GetOptions{}); err == nil {
		return false, nil
	} else if !apierrors.IsNotFound(err) {
		return false, err
	}
	pods, err := m.pods(ctx, name)
	return err == nil && len(pods) == 0, err
}

var (
	// errClaimNotBound and errVolumeNotOnNFS are why a claim's NFS server is not known, other than a failed read.
	errClaimNotBound  = errors.New("not bound")
	errVolumeNotOnNFS = errors.New("not on NFS")
)

// nfsServer is the NFS server of a claim's volume, or an error when it is not an NFS CSI volume bound to one.
func (m *MoverJobs) nfsServer(ctx context.Context, claim string) (string, error) {
	pvc, err := m.client.CoreV1().PersistentVolumeClaims(m.namespace).Get(ctx, claim, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if pvc.Spec.VolumeName == "" {
		return "", errClaimNotBound
	}
	pv, err := m.client.CoreV1().PersistentVolumes().Get(ctx, pvc.Spec.VolumeName, metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if pv.Spec.CSI == nil || pv.Spec.CSI.Driver != "nfs.csi.k8s.io" || pv.Spec.CSI.VolumeAttributes["server"] == "" {
		return "", fmt.Errorf("volume %s: %w", pv.Name, errVolumeNotOnNFS)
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

// DisksStorage is StoreStorage for the disks VMs are given: the store compared with their storage class's NFS server.
// When that cannot be told, why says so, in words of its own: never a server, a path or the cluster's own message.
func (m *MoverJobs) DisksStorage(ctx context.Context) (storage, why string) {
	if m.settings.DiskStorageClass == "" {
		return StoreStorageUnknown, "the disks' storage class is not named"
	}
	class, err := m.client.StorageV1().StorageClasses().Get(ctx, m.settings.DiskStorageClass, metav1.GetOptions{})
	switch {
	case err != nil:
		return StoreStorageUnknown, "the disks' storage class cannot be read: " + readFailure(ctx, err)
	case class.Provisioner != "nfs.csi.k8s.io" || class.Parameters["server"] == "":
		return StoreStorageUnknown, "the disks' storage class is not NFS"
	}
	store, err := m.nfsServer(ctx, m.settings.StoreClaim)
	if err != nil {
		return StoreStorageUnknown, "the store's NFS server is not known: " + readFailure(ctx, err)
	}
	if store == class.Parameters["server"] {
		return StoreSameStorage, ""
	}
	return StoreOtherStorage, ""
}

// readFailure says why a read failed in words of its own, as the cluster's message may name its address.
func readFailure(ctx context.Context, err error) string {
	switch {
	case ctx.Err() != nil:
		return "the cluster did not answer in time"
	case errors.Is(err, errClaimNotBound):
		return "its claim is not bound to a volume"
	case errors.Is(err, errVolumeNotOnNFS):
		return "its volume is not on NFS"
	case apierrors.IsNotFound(err):
		return "it is not there"
	case apierrors.IsForbidden(err):
		return "the API may not read it"
	default:
		return "the read failed"
	}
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
