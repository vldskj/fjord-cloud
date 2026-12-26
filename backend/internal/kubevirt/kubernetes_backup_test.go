package kubevirt

import (
	"encoding/base64"
	"fmt"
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

	// The jobs of the script. Its one volume of data is the one that the claim names.
	scripted := func(job map[string]any) error {
		t.Helper()
		claims, _, _ := unstructured.NestedSlice(job, "spec", "template", "spec", "volumes")
		data := volumes["data"]
		defer func() { volumes["data"] = data }()
		if len(claims) == 1 && strings.Contains(fmt.Sprint(claims), "claimName:k8s-1-etcd-backup") {
			volumes["data"] = volumes["backup"]
		}
		return pod(job, as, "spec", "template", "spec")
	}
	restore := func(file string) (check, restore error) {
		t.Helper()
		_, jobs, printed, err := restoreScript(t, "", "k8s-1", "k8s-1", file)
		if err != nil || len(jobs) != 2 {
			t.Fatalf("%v: %d jobs\n%s", err, len(jobs), printed)
		}
		if left := fmt.Sprint(jobs); strings.Contains(left, "CLUSTER_ID") || strings.Contains(left, "BACKUP_FILE") {
			t.Errorf("the job is not filled in: %s", left)
		}
		check = scripted(jobs[0])
		run("rm", "-f", etcd)
		restore = scripted(jobs[1])
		start()
		return check, restore
	}
	undo := func() error {
		t.Helper()
		_, jobs, printed, err := restoreScript(t, "", "", "--undo", "k8s-1")
		if err != nil || len(jobs) != 1 {
			t.Fatalf("%v: %d jobs\n%s", err, len(jobs), printed)
		}
		run("rm", "-f", etcd)
		err = scripted(jobs[0])
		start()
		return err
	}
	newest := files[len(files)-1]
	if check, err := restore("etcd-20200101T000000Z.db.gz"); check == nil || err == nil || value() != "changed" {
		t.Errorf("without the file: %v, %v, %s", check, err, value())
	}
	if check, err := restore(files[0]); check == nil || err == nil || value() != "changed" {
		t.Errorf("a broken file: %v, %v, %s", check, err, value())
	}
	if err := undo(); err != nil || value() != "changed" {
		t.Errorf("undone after a failure: %v, %s", err, value())
	}
	if check, err := restore(newest); check != nil || err != nil || value() != "saved" {
		t.Errorf("restored: %v, %v, %s", check, err, value())
	}
	run(append(ctl, "put", "/a", "later")...)
	if _, err := restore(newest); err == nil || value() != "later" {
		t.Errorf("a second time, over what the first replaced: %v, %s", err, value())
	}
	if err := undo(); err != nil || value() != "changed" {
		t.Errorf("undone: %v, %s", err, value())
	}
	if _, err := restore(newest); err != nil || value() != "saved" {
		t.Errorf("restored after undoing: %v, %s", err, value())
	}
}

// restoreScript runs deploy/dev/kamaji/restore-cluster.sh with a kubectl that only writes down what it is asked. Jobs whose
// names end in one of failing do not complete. It returns what was asked, the jobs that were made and what was printed.
func restoreScript(t *testing.T, failing, answer string, args ...string) (asked string, jobs []map[string]any, printed string, err error) {
	t.Helper()
	dir := t.TempDir()
	kubectl := `#!/bin/sh
cd "$(dirname "$0")"
echo "$*" >> asked
case "$*" in
*' create -f -') echo --- >> jobs; cat >> jobs ;;
*conditions*) case " $FAILING " in *" ${5##*-} "*) echo FailureTarget Failed ;; *) echo SuccessCriteriaMet Complete ;; esac ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(kubectl), 0o755); err != nil {
		t.Fatal(err)
	}
	command := exec.Command("bash", append([]string{"../../../deploy/dev/kamaji/restore-cluster.sh"}, args...)...)
	command.Env = append(os.Environ(), "FJORD_KUBECTL="+filepath.Join(dir, "kubectl"), "POLLS=1", "FAILING="+failing)
	command.Stdin = strings.NewReader(answer + "\n")
	out, err := command.CombinedOutput()
	raw, _ := os.ReadFile(filepath.Join(dir, "asked"))
	made, _ := os.ReadFile(filepath.Join(dir, "jobs"))
	for _, one := range strings.Split(string(made), "---\n") {
		if one == "" {
			continue
		}
		var job map[string]any
		if err := yaml.Unmarshal([]byte(one), &job); err != nil {
			t.Fatalf("%v:\n%s", err, one)
		}
		jobs = append(jobs, job)
	}
	return string(raw), jobs, string(out), err
}

func TestRestoreScript(t *testing.T) {
	const file, stop, start = "etcd-20261227T063000Z.db.gz", "scale sts/k8s-1-etcd --replicas=0", "scale sts/k8s-1-etcd --replicas=1"
	const deleteJobs = "delete job k8s-1-etcd-restore k8s-1-etcd-undo k8s-1-etcd-check --ignore-not-found --cascade=foreground"
	restore := []string{"k8s-1", file}
	for _, test := range []struct {
		name, failing, answer string
		args                  []string
		stops, starts, works  bool
		says                  string
	}{
		{"works", "", "k8s-1", restore, true, true, true, "Back to:  2026-12-27 06:30:00 UTC"},
		{"no such file", "check", "k8s-1", restore, false, false, false, "Nothing was changed."},
		{"another ID typed", "", "k8s-2", restore, false, false, false, "Nothing was changed."},
		{"nothing typed", "", "", restore, false, false, false, "Nothing was changed."},
		{"the job fails", "restore", "k8s-1", restore, true, false, false, "--undo k8s-1"},
		{"undo", "", "", []string{"--undo", "k8s-1"}, true, true, true, "has the data from before"},
		{"undo fails", "undo", "", []string{"--undo", "k8s-1"}, true, false, false, "--undo k8s-1"},
		{"finish", "", "", []string{"--finish", "k8s-1"}, false, true, true, "Restored k8s-1"},
		{"finish what failed", "restore", "", []string{"--finish", "k8s-1"}, false, false, false, "--undo k8s-1"},
	} {
		t.Run(test.name, func(t *testing.T) {
			asked, _, printed, err := restoreScript(t, test.failing, test.answer, test.args...)
			if (err == nil) != test.works || strings.Contains(asked, stop) != test.stops || strings.Contains(asked, start) != test.starts || !strings.Contains(printed, test.says) {
				t.Errorf("%v\n%s\n%s", err, asked, printed)
			}
			if test.args[0] != "--finish" && !strings.Contains(asked[:max(strings.Index(asked, stop), strings.Index(asked, "create"))], deleteJobs) {
				t.Errorf("a job from before may still run:\n%s", asked)
			}
			if test.starts && strings.LastIndex(asked, "conditions") > strings.Index(asked, start) {
				t.Errorf("etcd is started before the job is done:\n%s", asked)
			}
		})
	}
	for _, args := range [][]string{{}, {"k8s-1"}, {"k8s-1", "../x"}, {"", file}, {"--undo"}, {"--undo", "k8s-1", file}, {"--other", "k8s-1"}} {
		if asked, _, _, err := restoreScript(t, "", "k8s-1", args...); err == nil || asked != "" {
			t.Errorf("%q: %v: %s", args, err, asked)
		}
	}
}
