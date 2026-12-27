package kubevirt

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/config"
)

const olderEtcd = "quay.io/coreos/etcd:v3.6.12"

// upgradeCluster is what kubectl reaches when these tests run deploy/dev/kamaji/upgrade-etcd.sh: a file for each thing it
// keeps. The test binary stands for kubectl, see init.
type upgradeCluster struct {
	t     *testing.T
	dir   string
	fails string // a pattern of what does not work
	then  string // what is done to the lock at the first backup, or before a way back: "gone" or "another"
}

func newUpgradeCluster(t *testing.T, images ...string) *upgradeCluster {
	t.Helper()
	u := &upgradeCluster{t: t, dir: t.TempDir()}
	var ids []string
	for i, image := range images {
		id := fmt.Sprintf("k8s-%d", i+1)
		ids = append(ids, id)
		u.write(id+".etcd", image)
		u.write(id+".job", image+" "+image)
		u.write(id+".backup", "false ")
		u.write(id+".plane", "Ready v1.37.4 v1.37.4")
		u.write(id+".node", "a")
	}
	u.write("ids", strings.Join(ids, " "))
	u.write("nodes", "a ready=True  \nb ready=True true \nc ready=False  \nd ready=True  NoSchedule\ne ready=True  NoSchedule\n")
	return u
}

func (u *upgradeCluster) write(file, content string) {
	u.t.Helper()
	if err := os.WriteFile(filepath.Join(u.dir, file), []byte(content), 0o644); err != nil {
		u.t.Fatal(err)
	}
}

func (u *upgradeCluster) read(file string) string {
	raw, _ := os.ReadFile(filepath.Join(u.dir, file))
	return strings.TrimSpace(string(raw))
}

func (u *upgradeCluster) script(answer string, args ...string) (string, bool) {
	u.t.Helper()
	_ = os.Remove(filepath.Join(u.dir, "asked"))
	command := exec.Command("bash", append([]string{"../../../deploy/dev/kamaji/upgrade-etcd.sh"}, args...)...)
	command.Env = append(os.Environ(), "FJORD_KUBECTL="+os.Args[0], "POLLS=1", "PAUSE=0", "FAKE_UPGRADE="+u.dir, "FAKE_FAILS="+u.fails, "FAKE_THEN="+u.then)
	command.Stdin = strings.NewReader(answer + "\n")
	out, err := command.CombinedOutput()
	for _, id := range strings.Fields(u.read("ids")) {
		if u.read(id+"-etcd-restore-lock") == "mine" {
			u.t.Errorf("%v: a lock is left", args)
		}
	}
	return string(out), err == nil
}

// order fails unless all of these were asked of kubectl one after the other.
func (u *upgradeCluster) order(patterns ...string) {
	u.t.Helper()
	rest := u.read("asked")
	for _, p := range patterns {
		at := regexp.MustCompile("(?m)^" + p).FindStringIndex(rest)
		if at == nil {
			u.t.Fatalf("no %q at its place in:\n%s", p, u.read("asked"))
		}
		rest = rest[at[1]:]
	}
}

func init() {
	if dir := os.Getenv("FAKE_UPGRADE"); dir != "" {
		if err := fakeUpgradeKubectl(dir, os.Args[3:]); err != nil { // after -n fjord-kubernetes
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		os.Exit(0)
	}
}

func fakeUpgradeKubectl(dir string, args []string) error {
	file := func(name string) string { return filepath.Join(dir, name) }
	read := func(name string) string { raw, _ := os.ReadFile(file(name)); return string(raw) }
	write := func(name, content string) error { return os.WriteFile(file(name), []byte(content), 0o644) }
	line := strings.Join(args, " ")
	if args[0] == "create" && args[1] == "-f" {
		raw, err := os.ReadFile("/dev/stdin")
		if err != nil {
			return err
		}
		find := func(pattern string) string { return regexp.MustCompile(pattern).FindStringSubmatch(string(raw))[1] }
		line = "create pull " + find(`nodeName: (\S+)`) + " " + find(`image: (\S+)`)
		args = []string{"create", "job", "", find(`\n  name: (\S+)`), find(`:v([0-9.]+)`)}
	}
	if err := write("asked", read("asked")+line+"\n"); err != nil {
		return err
	}
	if fails := os.Getenv("FAKE_FAILS"); fails != "" && regexp.MustCompile("^"+fails).MatchString(line) {
		return fmt.Errorf("no connection")
	}
	id := regexp.MustCompile(`k8s-\d`).FindString(line)
	lock := id + "-etcd-restore-lock"
	if then := os.Getenv("FAKE_THEN"); then != "" && (strings.HasPrefix(line, "create job --from") || strings.HasPrefix(line, "get cronjob/"+id+"-etcd-backup -o jsonpath={.spec.suspend}") && read(id+".before") != "" && read(lock) != "") {
		if err := write(lock, map[string]string{"another": "another"}[then]); err != nil {
			return err
		}
	}
	switch what := args[0] + " " + args[1]; {
	case what == "create configmap":
		if read(args[2]) != "" {
			return fmt.Errorf("already exists")
		}
		fmt.Print("mine")
		return write(args[2], "mine")
	case what == "delete -f":
		raw, _ := os.ReadFile("/dev/stdin")
		if !strings.Contains(string(raw), `{"uid": "`+read(lock)+`"}`) {
			return fmt.Errorf("the UID in the precondition does not match")
		}
		return os.Remove(file(lock))
	case what == "get configmap":
		fmt.Print(read(args[2]))
	case what == "create job" && len(args) == 5:
		return write("log", "etcd Version: "+args[4]+"\n")
	case what == "create job":
		return write("log", "wrote /backup/etcd-20261227T000000Z.db.gz\n")
	case what == "get job" && strings.Contains(line, "{.metadata.name}"):
		fmt.Print(read(args[2]))
	case what == "get job":
		fmt.Print("SuccessCriteriaMet Complete")
	case args[0] == "logs":
		fmt.Print(read("log"))
	case what == "get nodes":
		fmt.Print(read("nodes"))
	case what == "get pods":
		fmt.Print("a\nd\nc\n")
	case what == "get pod":
		fmt.Print(read(id + ".node"))
	case what == "get node":
		if strings.Contains(read("nodes"), args[2]+" ready=True") {
			fmt.Print("True")
		}
	case what == "get sts":
		for _, one := range strings.Fields(read("ids")) {
			fmt.Println(one, read(one+".etcd"))
		}
	case what == "get sts/"+id+"-etcd" && strings.Contains(line, "image-checked"):
		fmt.Print(read(id + ".checked"))
	case what == "get sts/"+id+"-etcd" && strings.Contains(line, "annotations"):
		fmt.Print(read(id + ".before"))
	case what == "get sts/"+id+"-etcd" && strings.Contains(line, "replicas"):
		fmt.Print(cmp.Or(read(id+".replicas"), "1"))
	case what == "get sts/"+id+"-etcd":
		fmt.Print(read(id + ".etcd"))
	case what == "get cronjob/"+id+"-etcd-backup" && strings.Contains(line, "suspend"):
		off, _, _ := strings.Cut(read(id+".backup"), " ")
		fmt.Print(off)
	case what == "get cronjob/"+id+"-etcd-backup" && strings.Contains(line, "active"):
		_, active, _ := strings.Cut(read(id+".backup"), " ")
		fmt.Print(active)
	case what == "get cronjob/"+id+"-etcd-backup":
		fmt.Print(read(id + ".job"))
	case what == "get tenantcontrolplane/"+id:
		fmt.Print(read(id + ".plane"))
	case what == "get --raw":
		fmt.Print("ok")
	case args[0] == "annotate":
		for _, one := range args[2:] {
			name, image, _ := strings.Cut(one, "=")
			switch strings.TrimPrefix(name, "fjord-cloud.io/etcd-image-") {
			case "before":
				if err := write(id+".before", image); err != nil {
					return err
				}
			case "checked", "checked-":
				if err := write(id+".checked", image); err != nil {
					return err
				}
			}
		}
	case what == "set image":
		_, image, _ := strings.Cut(args[3], "=")
		if strings.HasPrefix(args[2], "cronjob/") {
			_, check, _ := strings.Cut(args[4], "=")
			return write(id+".job", image+" "+check)
		}
		return write(id+".etcd", image)
	}
	return nil
}

func TestUpgradeEtcd(t *testing.T) {
	t.Parallel()
	u := newUpgradeCluster(t, olderEtcd, config.DefaultEtcdImage, olderEtcd)
	out, ok := u.script("")
	if !ok || !strings.Contains(out, "k8s-1 "+olderEtcd+"\n") || !strings.Contains(out, "Upgrades go to "+config.DefaultEtcdImage) {
		t.Errorf("list: %s", out)
	}
	if out, ok = u.script("k8s-2", "k8s-1"); ok || strings.Contains(u.read("asked"), "create") {
		t.Errorf("another ID: %s", out)
	}
	out, ok = u.script("k8s-1", "k8s-1")
	if !ok || u.read("k8s-1.etcd") != config.DefaultEtcdImage || u.read("k8s-1.job") != config.DefaultEtcdImage+" "+config.DefaultEtcdImage || u.read("k8s-3.etcd") != olderEtcd {
		t.Fatalf("one: %v\n%s", ok, out)
	}
	u.order("create pull a "+config.DefaultEtcdImage, "create pull d ", "create configmap", "get tenantcontrolplane", "create job --from=cronjob/k8s-1-etcd-backup",
		"annotate", "set image sts/k8s-1-etcd", "rollout status", "get --raw", "set image cronjob", "create job --from", "annotate", "delete -f")
	if asked := u.read("asked"); strings.Contains(asked, "pull b") || strings.Contains(asked, "pull c") || strings.Contains(asked, "pull e") {
		t.Errorf("nodes that take no pods: %s", asked)
	}
	out, ok = u.script("k8s-1", "--back", "k8s-1")
	if !ok || u.read("k8s-1.etcd") != olderEtcd || u.read("k8s-1.job") != olderEtcd+" "+olderEtcd {
		t.Fatalf("back: %v\n%s", ok, out)
	}
	u.order("create pull a "+olderEtcd, "create configmap", "set image sts", "delete pod k8s-1-etcd-0", "rollout status", "get --raw", "set image cronjob")
	if out, ok = u.script("all", "--all"); !ok || u.read("k8s-1.etcd") != config.DefaultEtcdImage || u.read("k8s-3.etcd") != config.DefaultEtcdImage || !strings.Contains(out, "k8s-2 has "+config.DefaultEtcdImage+" already") {
		t.Errorf("all: %v\n%s", ok, out)
	}
	if out, ok = u.script("k8s-2", "--back", "k8s-2"); ok || !strings.Contains(out, "k8s-2 was not upgraded") {
		t.Errorf("back without an upgrade: %s", out)
	}
	for _, args := range [][]string{{"--back"}, {"--all", "k8s-1"}, {"k8s-1", "k8s-2"}, {"--other"}, {"../x"}} {
		if out, ok = u.script("", args...); ok || u.read("asked") != "" {
			t.Errorf("%v: %s", args, out)
		}
	}
}

// What stops it before etcd does leaves everything as it was, also the clusters after it.
func TestUpgradeEtcdStopsBeforeEtcd(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ file, content, fails, says string }{
		"a node cannot fetch it":  {fails: "create pull d", says: "no connection"},
		"no nodes to be read":     {fails: "get nodes", says: "no connection"},
		"jobs cannot be read":     {fails: "get job k8s-1-etcd-undo", says: "no connection"},
		"no backup":               {fails: "create job --from", says: "no connection"},
		"no answer":               {fails: "get --raw", says: "is not ready"},
		"a restore holds it":      {file: "k8s-1-etcd-restore-lock", content: "somebody", says: "restore-cluster.sh --unlock k8s-1"},
		"a restore's job runs":    {file: "k8s-1-etcd-restore", content: "k8s-1-etcd-restore ", says: "has not ended"},
		"a restore is unfinished": {file: "k8s-1.backup", content: "true ", says: "a restore is not finished"},
		"etcd is stopped":         {file: "k8s-1.replicas", content: "0", says: "a restore is not finished"},
		"its node is dead":        {file: "k8s-1.node", content: "c", says: "c, where etcd of k8s-1 is, is not Ready"},
		"a backup runs":           {file: "k8s-1.backup", content: "false k8s-1-etcd-backup-123", says: "A backup of k8s-1 runs now"},
		"the cluster is upgraded": {file: "k8s-1.plane", content: "Upgrading v1.37.4 v1.36.8", says: "is not settled"},
		"it has only begun":       {file: "k8s-1.plane", content: "Ready v1.37.4 v1.36.8", says: "is not settled"},
		"another minor version":   {file: "k8s-1.etcd", content: "quay.io/coreos/etcd:v3.5.37", says: "there is no way back"},
		"a newer one":             {file: "k8s-1.etcd", content: "quay.io/coreos/etcd:v3.6.99", says: "has the newer 3.6.99"},
		"an unknown one":          {file: "k8s-1.etcd", content: "example.com/etcd:latest", says: "is not known"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUpgradeCluster(t, olderEtcd, olderEtcd)
			if test.file != "" {
				u.write(test.file, test.content)
			}
			u.fails = test.fails
			had := u.read("k8s-1.etcd")
			out, ok := u.script("all", "--all")
			if ok || !strings.Contains(out, test.says) || !strings.Contains(out, "Nothing was changed") {
				t.Errorf("%v\n%s", ok, out)
			}
			if u.read("k8s-1.etcd") != had || u.read("k8s-2.etcd") != olderEtcd || strings.Contains(u.read("asked"), "set image") {
				t.Errorf("changed:\n%s", u.read("asked"))
			}
			if test.content == "somebody" && u.read(test.file) != "somebody" {
				t.Error("somebody else's lock is gone")
			}
		})
	}
}

// Once etcd is changed, the way back is named and the clusters after it are left alone.
func TestUpgradeEtcdFailsAfterwards(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct{ fails, says string }{
		"etcd does not come up":    {"rollout status", "Etcd of k8s-1 may be down. To go back to 3.6.12: "},
		"the backup job stays old": {"set image cronjob", "Etcd of k8s-1 may be down. To go back to 3.6.12: "},
		"no backup afterwards":     {"create job --from=cronjob/k8s-1-etcd-backup k8s-1-etcd-after", "its backups may not work"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUpgradeCluster(t, olderEtcd, olderEtcd)
			u.fails = test.fails
			if out, ok := u.script("all", "--all"); ok || !strings.Contains(out, test.says) || !strings.Contains(out, "upgrade-etcd.sh --back k8s-1") || u.read("k8s-2.etcd") != olderEtcd {
				t.Errorf("%v\n%s", ok, out)
			}
			u.fails = ""
			if out, ok := u.script("k8s-1", "--back", "k8s-1"); !ok || u.read("k8s-1.etcd") != olderEtcd {
				t.Errorf("back: %v\n%s", ok, out)
			}
			if out, ok := u.script("all", "--all"); !ok || u.read("k8s-1.etcd") != config.DefaultEtcdImage || u.read("k8s-2.etcd") != config.DefaultEtcdImage {
				t.Errorf("again: %v\n%s", ok, out)
			}
		})
	}
}

// The lock of a run may be taken away, and another run have its own.
func TestUpgradeEtcdLosesItsLock(t *testing.T) {
	t.Parallel()
	for then, left := range map[string]string{"gone": "", "another": "another"} {
		u := newUpgradeCluster(t, olderEtcd)
		u.then = then
		out, ok := u.script("k8s-1", "k8s-1")
		if ok || !strings.Contains(out, "The lock of this run was taken away") || u.read("k8s-1.etcd") != olderEtcd || u.read("k8s-1-etcd-restore-lock") != left {
			t.Errorf("%s: %v, lock %q\n%s", then, ok, u.read("k8s-1-etcd-restore-lock"), out)
		}
		untouched := func(out string) {
			t.Helper()
			if asked := u.read("asked"); !strings.Contains(out, "Nothing was changed") || strings.Contains(out, "--back") || strings.Contains(asked, "annotate") || strings.Contains(asked, "set image") {
				t.Errorf("%s: another's cluster is touched, or to be taken back:\n%s\n%s", then, out, asked)
			}
		}
		untouched(out)

		u = newUpgradeCluster(t, config.DefaultEtcdImage)
		u.write("k8s-1.before", olderEtcd)
		u.then = then
		if out, ok = u.script("k8s-1", "--back", "k8s-1"); ok || !strings.Contains(out, "The lock of this run was taken away") {
			t.Errorf("%s, back: %v\n%s", then, ok, out)
		}
		untouched(out)
	}
}

// One that was killed is finished by the next, which still knows what was before.
func TestUpgradeEtcdGoesOnAfterAnInterruption(t *testing.T) {
	t.Parallel()
	for name, jobs := range map[string]string{"after etcd": olderEtcd, "after the backup job": config.DefaultEtcdImage} {
		u := newUpgradeCluster(t, config.DefaultEtcdImage)
		u.write("k8s-1.job", jobs+" "+jobs)
		u.write("k8s-1.before", olderEtcd)
		out, ok := u.script("k8s-1", "k8s-1")
		if !ok || !strings.Contains(out, "To go back to 3.6.12: ") || strings.Contains(out, "back to 3.6.18") || u.read("k8s-1.before") != olderEtcd {
			t.Errorf("%s: %v\n%s", name, ok, out)
		}
		u.order("create job --from=cronjob/k8s-1-etcd-backup k8s-1-etcd-after")
		if out, ok = u.script("k8s-1", "k8s-1"); !ok || !strings.Contains(out, "already") {
			t.Errorf("%s, again: %v\n%s", name, ok, out)
		}
	}
}

func TestUpgradeEtcdBack(t *testing.T) {
	t.Parallel()
	upgraded := func() *upgradeCluster {
		u := newUpgradeCluster(t, config.DefaultEtcdImage)
		u.write("k8s-1.before", olderEtcd)
		return u
	}
	u := upgraded()
	u.fails = "create pull"
	if out, ok := u.script("k8s-1", "--back", "k8s-1"); !ok || u.read("k8s-1.etcd") != olderEtcd {
		t.Errorf("a node that cannot fetch the image: %v\n%s", ok, out)
	}
	for file, content := range map[string]string{"k8s-1.backup": "true ", "k8s-1.replicas": "0", "k8s-1.node": "c"} {
		u := upgraded()
		u.write(file, content)
		out, ok := u.script("k8s-1", "--back", "k8s-1")
		if ok || u.read("k8s-1.etcd") != config.DefaultEtcdImage || strings.Contains(u.read("asked"), "create") {
			t.Errorf("%s: %v\n%s", file, ok, out)
		}
		if file != "k8s-1.node" && !strings.Contains(out, "restore-cluster.sh --undo k8s-1") {
			t.Errorf("%s: no way out: %s", file, out)
		}
	}
}

// Two runs at once must not take each other's jobs.
func TestUpgradeEtcdNamesItsJobs(t *testing.T) {
	t.Parallel()
	names := map[string]bool{}
	for range 2 {
		u := newUpgradeCluster(t, olderEtcd)
		if out, ok := u.script("k8s-1", "k8s-1"); !ok {
			t.Fatal(out)
		}
		found := regexp.MustCompile(`delete job (fjord-etcd-pull-\S+) --wait=false`).FindAllStringSubmatch(u.read("asked"), -1)
		if len(found) != 2 {
			t.Errorf("jobs %v in\n%s", found, u.read("asked"))
		}
		for _, one := range found {
			if names[one[1]] {
				t.Errorf("%s twice", one[1])
			}
			names[one[1]] = true
		}
	}
}
