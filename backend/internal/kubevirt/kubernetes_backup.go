package kubevirt

import (
	"fmt"
	"hash/fnv"
	"strconv"

	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Each user cluster's etcd is saved every six hours to a volume of its own, which goes with the cluster. The files hold
// the cluster's secrets as they are, like etcd itself. How to restore one is in deploy/dev/kamaji/README.md.

const (
	etcdBackupsKept = 20
	// etcdBackupVolume holds that many of etcdQuota, also when nothing can be compressed.
	etcdBackupVolume = "4Gi"
)

var cronJobs = schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}

func etcdBackupName(id string) string { return etcdName(id) + "-backup" }

// Older ones go only now, so that a run that fails takes none with it.
var storeEtcdBackup = `set -eu
umask 077
file=/backup/etcd-$(date -u +%Y%m%dT%H%M%SZ).db.gz
trap 'rm -f "$file.part"' EXIT
find /backup -name '*.part' -mmin +60 -exec rm -f {} +
gzip -c /work/snapshot.db > "$file.part"
gzip -t "$file.part"
mv "$file.part" "$file"
ls -1 /backup | grep '^etcd-.*\.db\.gz$' | sort -r | tail -n +` + strconv.Itoa(etcdBackupsKept+1) + ` | sed 's|^|/backup/|' | xargs -r rm -f --
echo "wrote $file"
`

func etcdBackupLabels(cp domain.KubernetesControlPlane) map[string]any {
	labels := etcdLabels(cp)
	labels["app.kubernetes.io/component"] = "kubernetes-etcd-backup" // etcd's own would get it etcd's traffic
	return labels
}

func (c *ControlPlanes) buildEtcdBackupClaim(cp domain.KubernetesControlPlane) map[string]any {
	spec := map[string]any{
		"accessModes": []any{"ReadWriteOnce"},
		"resources":   map[string]any{"requests": map[string]any{"storage": etcdBackupVolume}},
	}
	if c.storageClass != "" {
		spec["storageClassName"] = c.storageClass
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "PersistentVolumeClaim",
		"metadata": map[string]any{"name": etcdBackupName(cp.ID), "namespace": c.namespace, "labels": etcdBackupLabels(cp)},
		"spec":     spec,
	}
}

// buildEtcdBackup builds the job that saves, checks and stores. The etcd image has no shell, so each step is a container.
// The check restores the file, since only that compares it with its checksum: "snapshot status" takes a changed one. A full
// etcd takes 322 MB of /work then.
func (c *ControlPlanes) buildEtcdBackup(cp domain.KubernetesControlPlane) map[string]any {
	container := func(name, image string, command []any, mounts ...any) map[string]any {
		return map[string]any{
			"name": name, "image": image, "imagePullPolicy": "IfNotPresent", "command": command,
			"securityContext": map[string]any{
				"runAsUser":                int64(0), // as etcd: the volume may be root's
				"allowPrivilegeEscalation": false,
				"readOnlyRootFilesystem":   true,
				"capabilities":             map[string]any{"drop": []any{"ALL"}},
			},
			"resources": map[string]any{
				"requests": map[string]any{"cpu": "20m", "memory": "32Mi"},
				"limits":   map[string]any{"memory": "256Mi"},
			},
			"volumeMounts": append([]any{map[string]any{"name": "work", "mountPath": "/work"}}, mounts...),
		}
	}
	at := fnv.New32a()
	_, _ = at.Write([]byte(cp.ID))
	return map[string]any{
		"apiVersion": "batch/v1", "kind": "CronJob",
		"metadata": map[string]any{"name": etcdBackupName(cp.ID), "namespace": c.namespace, "labels": etcdBackupLabels(cp)},
		"spec": map[string]any{
			// Not all clusters at once.
			"schedule":                   fmt.Sprintf("%d */6 * * *", at.Sum32()%60),
			"concurrencyPolicy":          "Forbid",
			"successfulJobsHistoryLimit": int64(1),
			"failedJobsHistoryLimit":     int64(2),
			"jobTemplate": map[string]any{"spec": map[string]any{
				"backoffLimit":          int64(2),
				"activeDeadlineSeconds": int64(1800),
				"template": map[string]any{
					"metadata": map[string]any{"labels": etcdBackupLabels(cp)},
					"spec": map[string]any{
						"restartPolicy":                "Never",
						"automountServiceAccountToken": false,
						"initContainers": []any{
							container("save", c.etcdImage, []any{
								"etcdctl", "--endpoints=https://" + c.etcdHost(cp.ID) + ":" + strconv.Itoa(etcdPort),
								"--cacert=/pki/ca.crt", "--cert=/pki/tls.crt", "--key=/pki/tls.key", "--command-timeout=10m",
								"snapshot", "save", "/work/snapshot.db",
							}, map[string]any{"name": "pki", "mountPath": "/pki", "readOnly": true}),
							container("check", c.etcdImage, []any{"etcdutl", "snapshot", "restore", "/work/snapshot.db", "--data-dir=/work/check"}),
						},
						"containers": []any{
							container("store", c.shellImage, []any{"sh", "-c", storeEtcdBackup}, map[string]any{"name": "backup", "mountPath": "/backup"}),
						},
						"volumes": []any{
							etcdCertificateVolume(cp.ID),
							map[string]any{"name": "work", "emptyDir": map[string]any{"sizeLimit": "512Mi"}},
							map[string]any{"name": "backup", "persistentVolumeClaim": map[string]any{"claimName": etcdBackupName(cp.ID)}},
						},
					},
				},
			}},
		},
	}
}
