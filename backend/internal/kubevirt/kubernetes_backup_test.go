package kubevirt

import (
	"encoding/base64"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// TestEtcdBackupForReal runs the containers of the backup and of deploy/dev/kamaji/restore-cluster.yaml one after the
// other against an etcd with our own command line. It needs FJORD_ETCD_TEST_RUNTIME, as TestKeepEtcdForReal does.
func TestEtcdBackupForReal(t *testing.T) {
	runtime := os.Getenv("FJORD_ETCD_TEST_RUNTIME")
	if runtime == "" {
		t.Skip("FJORD_ETCD_TEST_RUNTIME is not set")
	}
	const etcd, network = "fjord-etcd-backup-test", "fjord-etcd-backup-test"
	c := &ControlPlanes{namespace: "fjord-kubernetes", etcdImage: "quay.io/coreos/etcd:v3.6.12", shellImage: "docker.io/library/haproxy:3.4.10-alpine"}
	cp := domain.KubernetesControlPlane{ID: "k8s-1"}
	try := func(args ...string) (string, error) {
		out, err := exec.Command(runtime, args...).CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	run := func(args ...string) string {
		t.Helper()
		out, err := try(args...)
		if err != nil {
			t.Fatalf("%v: %v: %s", args, err, out)
		}
		return out
	}
	volumes := map[string]string{"data": etcd + "-data", "backup": etcd + "-backup", "work": etcd + "-work"}
	clean := func() {
		_, _ = try("rm", "-f", etcd)
		for _, volume := range volumes {
			_, _ = try("volume", "rm", "-f", volume)
		}
		_, _ = try("network", "rm", "-f", network)
	}
	clean()
	t.Cleanup(clean)
	run("network", "create", network)
	data, err := newEtcdCertificates(c.etcdHost(cp.ID), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	pki := t.TempDir()
	for _, file := range []string{"ca.crt", "tls.crt", "tls.key"} {
		content, _ := base64.StdEncoding.DecodeString(data[file].(string))
		if err := os.WriteFile(filepath.Join(pki, file), content, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// container turns a container of a manifest into a command.
	container := func(spec any, replace *strings.Replacer, flags ...string) (string, error) {
		s := spec.(map[string]any)
		args := append([]string{"run", "--network", network, "--read-only", "--cap-drop=ALL", "--user=0"}, flags...)
		for _, m := range s["volumeMounts"].([]any) {
			name, path := m.(map[string]any)["name"].(string), m.(map[string]any)["mountPath"].(string)
			if name == "pki" {
				args = append(args, "-v", pki+":"+path+":ro")
			} else {
				args = append(args, "-v", volumes[name]+":"+path)
			}
		}
		var command []string
		for _, a := range s["command"].([]any) {
			command = append(command, replace.Replace(a.(string)))
		}
		args = append(args, "--entrypoint", command[0], s["image"].(string))
		return try(append(args, command[1:]...)...)
	}
	as := strings.NewReplacer()
	pod := func(object map[string]any, replace *strings.Replacer, path ...string) error {
		t.Helper()
		first, _, _ := unstructured.NestedSlice(object, append(path, "initContainers")...)
		last, _, _ := unstructured.NestedSlice(object, append(path, "containers")...)
		for _, one := range append(first, last...) {
			out, err := container(one, replace, "--rm")
			t.Logf("%s: %v: %s", one.(map[string]any)["name"], err, out)
			if err != nil {
				return err
			}
		}
		return nil
	}
	ctl := []string{"exec", etcd, "etcdctl", "--endpoints=https://localhost:2379", "--cacert=/pki/ca.crt", "--cert=/pki/tls.crt", "--key=/pki/tls.key"}
	start := func() {
		t.Helper()
		servers, _, _ := unstructured.NestedSlice(c.buildEtcd(cp), "spec", "template", "spec", "containers")
		if out, err := container(servers[0], as, "-d", "--name", etcd, "--network-alias", c.etcdHost(cp.ID)); err != nil {
			t.Fatal(out)
		}
		for range 50 {
			if _, err := try(append(ctl, "endpoint", "health")...); err == nil {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
		t.Fatal(try("logs", etcd))
	}
	value := func() string { return run(append(ctl, "get", "/a", "--print-value-only")...) }

	start()
	run(append(ctl, "put", "/a", "saved")...)
	// Older backups: only the newest are kept.
	run("run", "--rm", "--user=0", "-v", volumes["backup"]+":/backup", "--entrypoint", "sh", c.shellImage, "-c",
		"for i in $(seq 10 34); do echo x > /backup/etcd-20200101T0000${i}Z.db.gz; done")
	if err := pod(c.buildEtcdBackup(cp), as, "spec", "jobTemplate", "spec", "template", "spec"); err != nil {
		t.Fatal(err)
	}
	files := strings.Fields(run("run", "--rm", "--user=0", "-v", volumes["backup"]+":/backup", "--entrypoint", "ls", c.shellImage, "/backup"))
	if len(files) != etcdBackupsKept || files[0] != "etcd-20200101T000016Z.db.gz" {
		t.Errorf("%d backups are kept: %v", len(files), files)
	}
	run(append(ctl, "put", "/a", "changed")...)
	// The check that the backup makes finds a changed file.
	steps, _, _ := unstructured.NestedSlice(c.buildEtcdBackup(cp), "spec", "jobTemplate", "spec", "template", "spec", "initContainers")
	run("run", "--rm", "--user=0", "-v", volumes["work"]+":/work", "--entrypoint", "sh", c.shellImage, "-c",
		"rm -rf /work/check; printf AAAAAAAA | dd of=/work/snapshot.db bs=1 seek=9000 conv=notrunc")
	if out, err := container(steps[1], as, "--rm"); err == nil || !strings.Contains(out, "sha256") {
		t.Errorf("a changed snapshot passes the check: %v: %s", err, out)
	}

	raw, err := os.ReadFile("../../../deploy/dev/kamaji/restore-cluster.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var job map[string]any
	if err := yaml.Unmarshal(raw, &job); err != nil {
		t.Fatal(err)
	}
	restore := func(file string) error {
		t.Helper()
		run("rm", "-f", etcd)
		err := pod(job, strings.NewReplacer("BACKUP_FILE", file), "spec", "template", "spec")
		start()
		return err
	}
	if err := restore("etcd-none.db.gz"); err == nil || value() != "changed" {
		t.Errorf("without the file: %v, %s", err, value())
	}
	if err := restore(files[0]); err == nil || value() != "changed" {
		t.Errorf("a broken file: %v, %s", err, value())
	}
	if err := restore(files[len(files)-1]); err != nil || value() != "saved" {
		t.Errorf("restored: %v, %s", err, value())
	}
	run(append(ctl, "put", "/a", "later")...)
	if err := restore(files[len(files)-1]); err == nil || value() != "later" {
		t.Errorf("a second time, over what the first replaced: %v, %s", err, value())
	}
}

// TestRestoreScript runs deploy/dev/kamaji/restore-cluster.sh with a kubectl that only writes down what it is asked.
func TestRestoreScript(t *testing.T) {
	const script = "../../../deploy/dev/kamaji/restore-cluster.sh"
	run := func(condition string, args ...string) (asked string, err error) {
		t.Helper()
		dir := t.TempDir()
		kubectl := "#!/bin/sh\necho \"$*\" >> " + dir + "/asked\ncase \"$*\" in *' create -f -') cat >> " + dir + "/asked;; *jsonpath*) echo '" + condition + "';; esac\n"
		if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil {
			t.Fatal(err)
		}
		command := exec.Command("bash", append([]string{script}, args...)...)
		command.Env = append(os.Environ(), "FJORD_KUBECTL="+filepath.Join(dir, "kubectl"), "POLLS=1")
		out, err := command.CombinedOutput()
		t.Logf("%s: %v\n%s", condition, err, out)
		raw, _ := os.ReadFile(filepath.Join(dir, "asked"))
		return string(raw), err
	}
	const file, again = "etcd-20261227T063000Z.db.gz", "scale sts/k8s-1-etcd --replicas=1"
	asked, err := run("SuccessCriteriaMet Complete", "k8s-1", file)
	if err != nil || strings.Index(asked, again) < strings.Index(asked, "jsonpath") || !strings.Contains(asked, `{"suspend":false}`) {
		t.Errorf("%v:\n%s", err, asked)
	}
	if strings.Contains(asked, "CLUSTER_ID") || strings.Contains(asked, "BACKUP_FILE") || !strings.Contains(asked, "claimName: data-k8s-1-etcd-0") || !strings.Contains(asked, "/backup/"+file) {
		t.Errorf("the job is not filled in:\n%s", asked)
	}
	for _, condition := range []string{"FailureTarget Failed", ""} {
		if asked, err := run(condition, "k8s-1", file); err == nil || strings.Contains(asked, again) {
			t.Errorf("%q: etcd is started: %v:\n%s", condition, err, asked)
		}
	}
	for _, args := range [][]string{{"k8s-1"}, {"k8s-1", "../x"}, {"", file}} {
		if asked, err := run("Complete", args...); err == nil || asked != "" {
			t.Errorf("%q: %v: %s", args, err, asked)
		}
	}
}
