package kubevirt

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"

	"github.com/vldskj/fjord-cloud/backend/internal/config"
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
	// The clusters and backups from before the current version.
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
	run("rm", "-f", etcd)
	c.etcdImage = config.DefaultEtcdImage
	start()
	if value() != "saved" {
		t.Errorf("after the change of etcd's version: %s", value())
	}
	run(append(ctl, "put", "/a", "changed")...)
	// The check that the backup makes finds a changed file.
	steps, _, _ := unstructured.NestedSlice(c.buildEtcdBackup(cp), "spec", "jobTemplate", "spec", "template", "spec", "initContainers")
	run("run", "--rm", "--user=0", "-v", volumes["work"]+":/work", "--entrypoint", "sh", c.shellImage, "-c",
		"rm -rf /work/check; printf AAAAAAAA | dd of=/work/snapshot.db bs=1 seek=9000 conv=notrunc")
	if out, err := container(steps[1], as, "--rm"); err == nil || !strings.Contains(out, "sha256") {
		t.Errorf("a changed snapshot passes the check: %v: %s", err, out)
	}

	// script runs restore-cluster.sh, whose jobs run in the containers.
	script := func(answer string, args ...string) error {
		t.Helper()
		run("rm", "-f", etcd)
		k := newFakeCluster(t)
		k.runtime, k.volumes = runtime, volumes
		printed, err := k.script(answer, args...)
		t.Logf("%v: %v\n%s", args, err, printed)
		start()
		return err
	}
	newest := files[len(files)-1]
	if err := script("k8s-1", "k8s-1", "etcd-20200101T000000Z.db.gz"); err == nil || value() != "changed" {
		t.Errorf("without the file: %v, %s", err, value())
	}
	if err := script("k8s-1", "k8s-1", files[0]); err == nil || value() != "changed" {
		t.Errorf("a broken file: %v, %s", err, value())
	}
	if err := script("k8s-1", "k8s-1", newest); err != nil || value() != "saved" {
		t.Errorf("restored: %v, %s", err, value())
	}
	run(append(ctl, "put", "/a", "later")...)
	before := strings.Fields(run("run", "--rm", "--user=0", "-v", volumes["data"]+":/data", "--entrypoint", "sh", c.shellImage, "-c", "cd /data; ls -d data.before-*"))
	if len(before) != 1 {
		t.Fatalf("kept: %v", before)
	}
	if err := script("k8s-1", "--undo", "k8s-1", before[0]); err != nil || value() != "changed" {
		t.Errorf("undone: %v, %s", err, value())
	}
	if err := script("k8s-1", "k8s-1", newest); err != nil || value() != "saved" {
		t.Errorf("restored after undoing: %v, %s", err, value())
	}
	// The way back to the version before, in case the new one does not do.
	run("rm", "-f", etcd)
	c.etcdImage = "quay.io/coreos/etcd:v3.6.12"
	start()
	if value() != "saved" {
		t.Errorf("back on the version before: %s", value())
	}
}

// What saves a backup and what restores it go up together.
func TestRestoreUsesTheSameEtcd(t *testing.T) {
	manifest, err := os.ReadFile("../../../deploy/dev/kamaji/restore-cluster.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(manifest), "image: "+config.DefaultEtcdImage+"\n") {
		t.Errorf("restore-cluster.yaml does not use %s", config.DefaultEtcdImage)
	}
}

// fakeCluster is what kubectl reaches in these tests: a folder with the volumes of one cluster, its jobs and what was
// asked. The test binary itself stands for kubectl, see init. It really runs the containers of the jobs, on the folders or,
// with a runtime, on volumes.
type fakeCluster struct {
	t       *testing.T
	dir     string
	runtime string
	volumes map[string]string
	fails   string // what kubectl is asked for in vain
	loses   string // at what kubectl is asked for another run gets the lock
	breaks  string // "<container>" does not run, "<container> halfway" stops after its first mv, "<container> lost" never ends
}

func newFakeCluster(t *testing.T) *fakeCluster {
	t.Helper()
	k := &fakeCluster{t: t, dir: t.TempDir()}
	for _, folder := range []string{"data", "backup", "work", "jobs"} {
		if err := os.MkdirAll(filepath.Join(k.dir, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return k
}

func (k *fakeCluster) script(answer string, args ...string) (string, error) {
	k.t.Helper()
	_ = os.Remove(filepath.Join(k.dir, "asked"))
	command := exec.Command("bash", append([]string{"../../../deploy/dev/kamaji/restore-cluster.sh"}, args...)...)
	command.Env = append(os.Environ(), "FJORD_KUBECTL="+os.Args[0], "POLLS=1", "FAKE_CLUSTER="+k.dir, "FAKE_BREAKS="+k.breaks, "FAKE_FAILS="+k.fails, "FAKE_LOSES="+k.loses, "FAKE_RUNTIME="+k.runtime,
		"FAKE_VOLUMES="+k.volumes["data"]+" "+k.volumes["backup"]+" "+k.volumes["work"])
	command.Stdin = strings.NewReader(answer + "\n")
	out, err := command.CombinedOutput()
	return string(out), err
}

func (k *fakeCluster) read(file string) string {
	raw, _ := os.ReadFile(filepath.Join(k.dir, file))
	return strings.TrimSpace(string(raw))
}

func (k *fakeCluster) write(file, content string) {
	k.t.Helper()
	path := filepath.Join(k.dir, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		k.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		k.t.Fatal(err)
	}
}

// contents lists what the data folders hold, the one that etcd uses first.
func (k *fakeCluster) contents() (now string, kept []string) {
	k.t.Helper()
	files, err := filepath.Glob(filepath.Join(k.dir, "data", "data.*", "value"))
	if err != nil {
		k.t.Fatal(err)
	}
	for _, file := range files {
		raw, _ := os.ReadFile(file)
		kept = append(kept, string(raw))
	}
	slices.Sort(kept)
	return k.read("data/data/value"), kept
}

func init() {
	if dir := os.Getenv("FAKE_CLUSTER"); dir != "" {
		fakeKubectl(dir, os.Args[3:]) // after -n fjord-kubernetes
		os.Exit(0)
	}
}

func fakeKubectl(dir string, args []string) {
	stop := func(why any) {
		fmt.Fprintln(os.Stderr, why)
		os.Exit(1)
	}
	asked, err := os.OpenFile(filepath.Join(dir, "asked"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		stop(err)
	}
	line := strings.Join(args, " ")
	_, _ = fmt.Fprintln(asked, line)
	job := func(name string) string { return filepath.Join(dir, "jobs", strings.TrimPrefix(name, "job/")) }
	show := func(file string) {
		raw, err := os.ReadFile(file)
		if err != nil {
			stop(err)
		}
		fmt.Print(string(raw))
	}
	if loses := os.Getenv("FAKE_LOSES"); loses != "" && strings.HasPrefix(line, loses) {
		if err := os.WriteFile(filepath.Join(dir, "lock"), []byte("another"), 0o644); err != nil {
			stop(err)
		}
	}
	lock, _ := os.ReadFile(filepath.Join(dir, "lock"))
	uid := map[bool]string{true: "another", false: "uid"}[string(lock) == "another"]
	switch {
	case strings.HasPrefix(line, os.Getenv("FAKE_FAILS")) && os.Getenv("FAKE_FAILS") != "":
		stop("no connection")
	case strings.HasPrefix(line, "create configmap "):
		if _, err := os.Stat(filepath.Join(dir, "lock")); err == nil {
			stop("already exists")
		}
		_, holder, _ := strings.Cut(args[3], "=holder=")
		if err := os.WriteFile(filepath.Join(dir, "lock"), []byte(holder), 0o644); err != nil {
			stop(err)
		}
		fmt.Print("uid")
	case strings.HasPrefix(line, "get configmap "):
		if raw, err := os.ReadFile(filepath.Join(dir, "lock")); err == nil {
			fmt.Print(map[bool]string{true: uid}[strings.Contains(line, "uid")])
			if strings.Contains(line, "holder") {
				fmt.Print(map[bool]string{true: " "}[strings.Contains(line, "uid")], string(raw))
			}
		}
	case strings.HasPrefix(line, "get tenantcontrolplane/"):
		raw, _ := os.ReadFile(filepath.Join(dir, "plane"))
		fmt.Print(string(raw))
	case strings.HasPrefix(line, "delete -f - --raw "):
		raw, _ := io.ReadAll(os.Stdin)
		if !strings.HasSuffix(line, "/configmaps/k8s-1-etcd-restore-lock") || !strings.Contains(string(raw), `{"uid": "`+uid+`"}`) {
			stop("another lock")
		}
		_ = os.Remove(filepath.Join(dir, "lock"))
	case line == "create -f -":
		raw, _ := io.ReadAll(os.Stdin)
		var object map[string]any
		if err := yaml.Unmarshal(raw, &object); err != nil || strings.Contains(string(raw), "CLUSTER_ID") || strings.Contains(string(raw), "BACKUP_FILE") || strings.Contains(string(raw), "RESTORE_TIME") {
			stop(fmt.Sprintf("not a job: %v\n%s", err, raw))
		}
		name, _, _ := unstructured.NestedString(object, "metadata", "name")
		out, result := fakeJob(dir, object)
		if os.WriteFile(job(name)+".log", []byte(out), 0o644) != nil || os.WriteFile(job(name), []byte(result), 0o644) != nil {
			stop("cannot write")
		}
	case strings.HasPrefix(line, "delete job "):
		for _, name := range args[2:] {
			_, _ = os.Remove(job(name)), os.Remove(job(name)+".log")
		}
	case strings.HasPrefix(line, "logs "):
		show(job(args[1]) + ".log")
	case strings.HasPrefix(line, "get job "):
		for _, name := range args[2:] {
			if _, err := os.Stat(job(name)); err == nil && strings.HasSuffix(line, "-o name") {
				fmt.Println("job/" + name)
			} else if strings.HasPrefix(name, "k8s-") && (err == nil || !strings.Contains(line, "--ignore-not-found")) {
				if strings.Contains(line, "{.metadata.name}") {
					fmt.Print(name + " ")
				}
				show(job(name))
			}
		}
	case strings.HasPrefix(line, "annotate "):
		_, value, _ := strings.Cut(args[2], "=")
		if err := os.WriteFile(filepath.Join(dir, "note"), []byte(value), 0o644); err != nil {
			stop(err)
		}
	case strings.Contains(line, `{.metadata.annotations.fjord-cloud\.io/restore-goes-back-to}`):
		raw, _ := os.ReadFile(filepath.Join(dir, "note"))
		fmt.Print(string(raw))
	case strings.HasPrefix(line, "get pvc "):
		fmt.Print(cmp.Or(os.Getenv("FAKE_VOLUME"), "2Gi"))
	case strings.HasPrefix(line, "scale "):
		if err := os.WriteFile(filepath.Join(dir, "replicas"), []byte(line[len(line)-1:]), 0o644); err != nil {
			stop(err)
		}
	}
}

// fakeJob runs the containers of a job and returns their output and the conditions of the job.
func fakeJob(dir string, job map[string]any) (string, string) {
	claims := map[string]string{} // volume of the pod: folder
	volumes, _, _ := unstructured.NestedSlice(job, "spec", "template", "spec", "volumes")
	for _, one := range volumes {
		v := one.(map[string]any)
		claim, _, _ := unstructured.NestedString(v, "persistentVolumeClaim", "claimName")
		claims[v["name"].(string)] = map[string]string{"": "work", "k8s-1-etcd-backup": "backup", "data-k8s-1-etcd-0": "data"}[claim]
	}
	first, _, _ := unstructured.NestedSlice(job, "spec", "template", "spec", "initContainers")
	last, _, _ := unstructured.NestedSlice(job, "spec", "template", "spec", "containers")
	jobName, _, _ := unstructured.NestedString(job, "metadata", "name")
	runtime, real := os.Getenv("FAKE_RUNTIME"), strings.Split(os.Getenv("FAKE_VOLUMES"), " ")
	broken, how, _ := strings.Cut(os.Getenv("FAKE_BREAKS"), " ")
	var out strings.Builder
	for _, one := range append(first, last...) {
		c := one.(map[string]any)
		var command []string
		for _, a := range c["command"].([]any) {
			command = append(command, a.(string))
		}
		if broken == c["name"] || broken == strings.TrimPrefix(jobName, "k8s-1-etcd-") {
			switch how {
			case "lost":
				return out.String(), ""
			case "halfway":
				at := strings.LastIndex(command[2], "\nmv ")
				command[2] = command[2][:at] + "\nexit 1" + command[2][at:]
			default:
				return out.String(), "FailureTarget Failed"
			}
		}
		if runtime != "" {
			args := []string{"run", "--rm", "--user=0", "--entrypoint", command[0]}
			for _, m := range c["volumeMounts"].([]any) {
				mount := m.(map[string]any)
				volume := map[string]string{"data": real[0], "backup": real[1], "work": real[2]}[claims[mount["name"].(string)]]
				flags := ""
				if mount["readOnly"] == true {
					flags = ":ro"
				}
				args = append(args, "-v", volume+":"+mount["mountPath"].(string)+flags)
			}
			command = append(append([]string{runtime}, append(args, c["image"].(string))...), command[1:]...)
		} else {
			if command[0] == "etcdutl" { // the backup of these tests is the value itself
				folder := strings.TrimPrefix(command[4], "--data-dir=")
				command = []string{"sh", "-euc", "mkdir " + folder + "; cp /work/snapshot.db " + folder + "/value"}
			}
			for _, m := range c["volumeMounts"].([]any) {
				mount := m.(map[string]any)
				path := mount["mountPath"].(string)
				command[2] = regexp.MustCompile(`(^|[\s"=])`+path+`\b`).ReplaceAllString(command[2], "${1}"+filepath.Join(dir, claims[mount["name"].(string)]))
			}
		}
		printed, err := exec.Command(command[0], command[1:]...).CombinedOutput()
		out.Write(printed)
		if err != nil {
			return out.String(), "FailureTarget Failed"
		}
	}
	return out.String(), "SuccessCriteriaMet Complete"
}

const testBackup = "etcd-20261227T063000Z.db.gz"

// ready is a cluster whose etcd holds "own", with a backup that holds "backup".
func ready(t *testing.T) *fakeCluster {
	t.Helper()
	k := newFakeCluster(t)
	k.write("data/data/value", "own")
	k.write("replicas", "1")
	var file bytes.Buffer
	w := gzip.NewWriter(&file)
	_, _ = w.Write([]byte("backup"))
	_ = w.Close()
	k.write("backup/"+testBackup, file.String())
	return k
}

func (k *fakeCluster) expect(step string, err error, works bool, printed, says, replicas, now string, kept ...string) {
	k.t.Helper()
	holds, others := k.contents()
	if (err == nil) != works || !strings.Contains(printed, says) || k.read("replicas") != replicas || holds != now || !slices.Equal(others, kept) {
		k.t.Fatalf("%s: %v, replicas %s, etcd holds %q, kept %q\n%s\n%s", step, err, k.read("replicas"), holds, others, printed, k.read("asked"))
	}
	// Etcd never starts while a job may move the data, and stops only with jobs from before gone.
	asked := k.read("asked")
	if i := strings.Index(asked, "--replicas=0"); i >= 0 && !strings.Contains(asked[:i], "delete job k8s-1-etcd-restore k8s-1-etcd-undo") {
		k.t.Errorf("%s: a job from before may still run:\n%s", step, asked)
	}
	if i := strings.Index(asked, "--replicas=1"); i >= 0 && strings.Contains(asked[i:], "create -f -") {
		k.t.Errorf("%s: a job starts after etcd:\n%s", step, asked)
	}
}

func TestRestoreLosesNothing(t *testing.T) {
	t.Parallel()
	k := ready(t)
	now := func(value string) { k.write("data/data/value", value) }
	wait := func() { time.Sleep(1100 * time.Millisecond) } // the names go by the second

	out, err := k.script("k8s-1", "k8s-1", testBackup)
	k.expect("restore", err, true, out, "Back to:  2026-12-27 06:30:00 UTC", "1", "backup", "own")
	now("months later")
	wait()
	out, err = k.script("k8s-1", "k8s-1", testBackup)
	k.expect("a second restore, months later", err, true, out, "", "1", "backup", "months later", "own")
	wait()
	out, err = k.script("k8s-1", "--undo", "k8s-1")
	k.expect("undo goes to the data of the second", err, true, out, "Back to:  the data as it was at 2", "1", "months later", "backup", "own")
	undone := regexp.MustCompile(`--undo k8s-1 (data\.undone-\S+)`).FindStringSubmatch(out)
	if undone == nil {
		t.Fatalf("no way back is named:\n%s", out)
	}
	wait()
	out, err = k.script("k8s-1", "--undo", "k8s-1")
	k.expect("undo again", err, true, out, "To go to one of these instead: ", "1", "months later", "backup", "own")
	if !regexp.MustCompile(`--undo k8s-1 <folder>\n\d+ KB  data\.before-`).MatchString(out) {
		t.Errorf("the folders are not named:\n%s", out)
	}
	out, err = k.script("k8s-1", "--undo", "k8s-1", undone[1])
	k.expect("undo the undo", err, true, out, "", "1", "backup", "months later", "own")
	wait()
	now("changed")
	out, err = k.script("k8s-1", "k8s-1", testBackup)
	k.expect("a third restore", err, true, out, "", "1", "backup", "changed", "months later", "own")
	wait()
	out, err = k.script("k8s-1", "--undo", "k8s-1")
	k.expect("undo the third", err, true, out, "", "1", "changed", "backup", "months later", "own")

	out, err = k.script("k8s-1", "--list", "k8s-1")
	k.expect("list", err, true, out, "KB  "+strings.TrimSpace(k.first("data.undone-*")), "1", "changed", "backup", "months later", "own")
	out, err = k.script("k8s-2", "--remove", "k8s-1", k.first("data.undone-*"))
	k.expect("remove without the ID", err, false, out, "Nothing was changed.", "1", "changed", "backup", "months later", "own")
	out, err = k.script("k8s-1", "--remove", "k8s-1", k.first("data.undone-*"))
	k.expect("remove", err, true, out, "Deleted data.undone-", "1", "changed", "backup", "own")
}

func (k *fakeCluster) first(pattern string) string {
	files, _ := filepath.Glob(filepath.Join(k.dir, "data", pattern))
	if len(files) == 0 {
		return ""
	}
	return filepath.Base(files[0])
}

func TestRestoreStopsBeforeEtcd(t *testing.T) {
	for _, test := range []struct{ name, answer, file, volume, says string }{
		{"no such file", "k8s-1", "etcd-20200101T000000Z.db.gz", "2Gi", "There is no etcd-20200101T000000Z.db.gz"},
		{"another ID", "k8s-2", testBackup, "2Gi", "That is not k8s-1."},
		{"no answer", "", testBackup, "2Gi", "That is not k8s-1."},
		{"no room", "k8s-1", testBackup, "0Gi", "--remove k8s-1 <folder>"},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("FAKE_VOLUME", test.volume)
			k := ready(t)
			k.write("data/data.before-20200101T000000Z/value", "old")
			out, err := k.script(test.answer, "k8s-1", test.file)
			k.expect(test.name, err, false, out, test.says, "1", "own", "old")
			if !strings.Contains(out, "Nothing was changed.") || strings.Contains(k.read("asked"), "scale") || strings.Contains(k.read("asked"), "annotate") {
				t.Errorf("%s\n%s", out, k.read("asked"))
			}
		})
	}
	k := ready(t)
	for _, args := range [][]string{{}, {"k8s-1"}, {"k8s-1", "../x"}, {"", testBackup}, {"--undo"}, {"--undo", "k8s-1", "data"}, {"--remove", "k8s-1"}, {"--remove", "k8s-1", "data"}, {"--other", "k8s-1"}} {
		if _, err := k.script("k8s-1", args...); err == nil || k.read("asked") != "" {
			t.Errorf("%q: %v: %s", args, err, k.read("asked"))
		}
	}
	out, err := k.script("", "--finish", "k8s-1")
	k.expect("nothing to finish", err, false, out, "There is no restore of k8s-1 to finish.", "1", "own")
}

func TestRestoreOneAtATime(t *testing.T) {
	t.Parallel()
	k := ready(t)
	k.breaks = "swap lost"
	_, _ = k.script("k8s-1", "k8s-1", testBackup)
	k.breaks = ""
	if k.read("lock") != "" {
		t.Error("a run that ended keeps its lock")
	}
	jobs := func() bool { _, err := os.Stat(filepath.Join(k.dir, "jobs", "k8s-1-etcd-restore")); return err == nil }
	out, err := k.script("k8s-1", "k8s-1", testBackup)
	k.expect("a restore beside a job", err, false, out, "The job k8s-1-etcd-restore of a run before still works", "0", "own")
	out, err = k.script("k8s-2", "--undo", "k8s-1")
	k.expect("another ID", err, false, out, "That is not k8s-1.", "0", "own")
	if !jobs() {
		t.Error("a job is stopped without the cluster's ID")
	}

	k.fails = "get job k8s-1-etcd-undo"
	for _, args := range [][]string{{"k8s-1", testBackup}, {"--undo", "k8s-1"}} {
		out, err = k.script("k8s-1", args...)
		k.expect("jobs that cannot be read", err, false, out, "no connection", "0", "own")
		if !jobs() {
			t.Error("a job is stopped that may not have been seen")
		}
	}
	k.fails = "create configmap"
	out, err = k.script("k8s-1", "--undo", "k8s-1")
	k.expect("no lock to be had", err, false, out, "The lock of k8s-1 could not be made.", "0", "own")
	k.fails = ""

	k.write("lock", "somebody on a host")
	for _, args := range [][]string{{"k8s-1", testBackup}, {"--undo", "k8s-1"}, {"--finish", "k8s-1"}, {"--remove", "k8s-1", "data.before-20200101T000000Z"}} {
		out, err = k.script("k8s-1", args...)
		k.expect(args[0], err, false, out, "somebody on a host", "0", "own")
		if !jobs() || k.read("lock") == "" || strings.Contains(k.read("asked"), "delete") {
			t.Errorf("%v works in spite of the lock:\n%s", args, k.read("asked"))
		}
	}
	out, err = k.script("k8s-1", "--unlock", "k8s-1")
	k.expect("unlock", err, true, out, "Its job k8s-1-etcd-restore still runs.", "0", "own")
	out, err = k.script("k8s-1\nk8s-1", "--undo", "k8s-1")
	k.expect("undo", err, true, out, "It is stopped first.", "1", "own")
	if k.read("lock") != "" || jobs() {
		t.Error("something is left")
	}
}

// While a person reads the question, or old jobs go, another run may get the lock. What it does must not be touched, nor
// anybody be told to undo it.
func TestRestoreLosesItsLock(t *testing.T) {
	t.Parallel()
	const older = "data.before-20200101T000000Z"
	const question, jobs = "get sts/k8s-1-etcd -o jsonpath={.metadata.labels", "delete job k8s-1-etcd-restore k8s-1-etcd-undo"
	for _, args := range [][]string{{"k8s-1", testBackup}, {"--undo", "k8s-1", older}, {"--undo", "k8s-1"}, {"--remove", "k8s-1", older}} {
		for _, loses := range []string{question, jobs} {
			k := ready(t)
			k.write("data/"+older+"/value", "old")
			k.loses = loses
			out, err := k.script("k8s-1", args...)
			k.expect(fmt.Sprint(args, loses), err, false, out, "The lock of this run was taken away", "1", "own", "old")
			asked := k.read("asked")
			if strings.Contains(out, "FAILED. Etcd") || strings.Contains(asked, "scale") || strings.Contains(asked, "annotate") || k.read("lock") != "another" ||
				loses == question && strings.Contains(asked, jobs) {
				t.Errorf("%v, lost at %q:\n%s\n%s", args, loses, out, asked)
			}
		}
	}

	k := ready(t)
	k.breaks = "swap lost"
	_, _ = k.script("k8s-1", "k8s-1", testBackup)
	k.breaks, k.loses = "", question
	out, err := k.script("k8s-1", "--undo", "k8s-1")
	k.expect("undo with a job", err, false, out, "Nothing was changed.", "0", "own")
	if strings.Contains(k.read("asked"), jobs) {
		t.Errorf("the job of another is stopped:\n%s", k.read("asked"))
	}

	k = ready(t)
	k.fails = "scale sts/k8s-1-etcd --replicas=1"
	out, err = k.script("k8s-1", "k8s-1", testBackup)
	k.expect("etcd does not start", err, false, out, "To go on: ", "0", "backup", "own")
	out, err = k.script("k8s-1", "--finish", "k8s-1")
	k.expect("nor afterwards", err, false, out, "FAILED. The backup is in place", "0", "backup", "own")
	k.fails, k.loses = "", "logs job/k8s-1-etcd-restore"
	out, err = k.script("k8s-1", "--finish", "k8s-1")
	k.expect("finish", err, false, out, "FAILED. This run moved no data", "0", "backup", "own")
}

func TestRemovingAFolderSaysWhatItMeans(t *testing.T) {
	t.Parallel()
	k := ready(t)
	out, err := k.script("k8s-1", "k8s-1", testBackup)
	k.expect("restore", err, true, out, "", "1", "backup", "own")
	folder := k.first("data.before-*")
	k.fails = "get job k8s-1-etcd-restore k8s-1-etcd-undo"
	out, err = k.script("k8s-1", "--remove", "k8s-1", folder)
	k.expect("without an answer about the jobs", err, false, out, "Nothing was changed.", "1", "backup", "own")
	k.fails = "get sts/k8s-1-etcd -o jsonpath={.metadata.annotations"
	out, err = k.script("k8s-1", "--undo", "k8s-1")
	k.expect("without an answer about the way back", err, false, out, "no connection", "1", "backup", "own")
	k.fails = ""
	out, err = k.script("k8s-1", "--remove", "k8s-1", folder)
	k.expect("the folder that undo needs", err, true, out, "It is the data that --undo goes back to.", "1", "backup")
}

// An older restore has left a folder in each: undo must not go there.
func TestUndoAfterAnInterruption(t *testing.T) {
	t.Parallel()
	const older = "data.before-20200101T000000Z"
	for _, test := range []struct {
		name, breaks, now string
		kept              []string
	}{
		{"before the restore", "unpack", "own", []string{"old"}},
		{"before the data is moved", "swap", "own", []string{"old"}},
		{"between the two moves", "swap halfway", "", []string{"old", "own"}},
		{"with the job still there", "swap lost", "own", []string{"old"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			k := ready(t)
			k.write("data/"+older+"/value", "old")
			k.write("note", older)
			k.breaks = test.breaks
			out, err := k.script("k8s-1", "k8s-1", testBackup)
			k.expect("interrupted", err, false, out, "--undo k8s-1", "0", test.now, test.kept...)
			k.breaks = ""
			if test.now == "" {
				out, err = k.script("k8s-1", "k8s-1", testBackup)
				k.expect("a restore over it", err, false, out, "--undo k8s-1", "0", test.now, test.kept...)
			}
			out, err = k.script("k8s-1\nk8s-1", "--undo", "k8s-1")
			k.expect("undo", err, true, out, "", "1", "own", "old")
		})
	}
	k := ready(t)
	out, err := k.script("k8s-1", "k8s-1", testBackup)
	k.expect("restore", err, true, out, "", "1", "backup", "own")
	k.breaks = "undo halfway"
	out, err = k.script("k8s-1", "--undo", "k8s-1")
	k.expect("an undo interrupted between its moves", err, false, out, "--undo k8s-1", "0", "", "backup", "own")
	k.breaks = ""
	out, err = k.script("k8s-1", "--undo", "k8s-1")
	k.expect("undo again", err, true, out, "", "1", "own", "backup")
}

// A restore goes on in a cluster that is being changed, but says so.
func TestRestoreTellsOfOtherChanges(t *testing.T) {
	t.Parallel()
	for plane, says := range map[string]string{
		"|Ready|v1.37.4|v1.37.4":                     "",
		"|Ready|v1.37.4|v1.36.8":                     "the upgrade of k8s-1 from v1.36.8 to v1.37.4 is not finished",
		"|Upgrading|v1.37.4|v1.37.4":                 "is not finished",
		"2026-12-27T01:02:03Z|Ready|v1.37.4|v1.37.4": "k8s-1 is being deleted since 2026-12-27T01:02:03Z",
	} {
		k := ready(t)
		k.write("plane", plane)
		out, err := k.script("k8s-1", "k8s-1", testBackup)
		if err != nil || (says == "") == strings.Contains(out, "Note: ") || !strings.Contains(out, says) {
			t.Errorf("%s: %v\n%s", plane, err, out)
		}
	}
}
