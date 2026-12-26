package kubevirt

import (
	"encoding/json"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/GehirnInc/crypt/sha512_crypt"
	"sigs.k8s.io/yaml"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

func TestBuildResourcesUsesRunStrategyAndDataVolumeSource(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{
			ID:            "platform-web-01",
			ProjectID:     "platform",
			Name:          "web-01",
			ImageID:       "platform-cirros",
			MachineTypeID: "small",
			Status:        "Provisioning",
			CPU:           1,
			MemoryBytes:   512 * 1024 * 1024,
			RootDiskBytes: 2 * 1024 * 1024 * 1024,
		},
		Image: domain.Image{
			ID:        "platform-cirros",
			ProjectID: "platform",
			SourceURL: "https://example.invalid/cirros.img",
		},
	}

	resources := BuildResources("fjord-vms", "test-delete", plan)

	if resources.DataVolume["apiVersion"] != "cdi.kubevirt.io/v1beta1" {
		t.Fatalf("expected CDI DataVolume apiVersion, got %#v", resources.DataVolume["apiVersion"])
	}
	dvSpec := resources.DataVolume["spec"].(map[string]any)
	source := dvSpec["source"].(map[string]any)
	httpSource := source["http"].(map[string]any)
	if httpSource["url"] != "https://example.invalid/cirros.img" {
		t.Fatalf("expected image source URL, got %#v", httpSource["url"])
	}
	pvc := dvSpec["pvc"].(map[string]any)
	if pvc["storageClassName"] != "test-delete" {
		t.Fatalf("expected storage class test-delete, got %#v", pvc["storageClassName"])
	}

	vmSpec := resources.VirtualMachine["spec"].(map[string]any)
	if vmSpec["runStrategy"] != "Always" {
		t.Fatalf("expected runStrategy Always, got %#v", vmSpec["runStrategy"])
	}
	template := vmSpec["template"].(map[string]any)
	templateSpec := template["spec"].(map[string]any)
	domainSpec := templateSpec["domain"].(map[string]any)
	cpu := domainSpec["cpu"].(map[string]any)
	if cpu["cores"] != int64(1) {
		t.Fatalf("expected 1 core, got %#v", cpu["cores"])
	}
	resourceRequests := domainSpec["resources"].(map[string]any)
	requests := resourceRequests["requests"].(map[string]any)
	if requests["memory"] != "512Mi" {
		t.Fatalf("expected 512Mi memory, got %#v", requests["memory"])
	}
}

func TestBuildResourcesAddsCloudInitNoCloudWhenProvided(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{ID: "platform-cirros", SourceURL: "https://example.invalid/cirros.img"},
		CloudInit: &domain.CloudInitConfig{
			Username:     "cloudia",
			Password:     "cloudia",
			SSHPublicKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey cloudia@test",
		},
	}

	resources := BuildResources("fjord-vms", "test-delete", plan)

	templateSpec := resources.VirtualMachine["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	volumes := templateSpec["volumes"].([]any)
	if len(volumes) != 2 {
		t.Fatalf("expected rootdisk and cloudinitdisk volumes, got %#v", volumes)
	}
	userData := firstBootData(t, resources)
	for _, want := range []string{
		"#cloud-config",
		"name: cloudia",
		"shell: /bin/sh",
		"ssh_pwauth: true",
		"    cloudia:$6$",
		"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey cloudia@test",
	} {
		if !strings.Contains(userData, want) {
			t.Fatalf("expected userData to contain %q, got:\n%s", want, userData)
		}
	}
	disks := templateSpec["domain"].(map[string]any)["devices"].(map[string]any)["disks"].([]any)
	if len(disks) != 2 {
		t.Fatalf("expected rootdisk and cloudinitdisk disks, got %#v", disks)
	}
	if disks[1].(map[string]any)["name"] != "cloudinitdisk" {
		t.Fatalf("expected cloudinitdisk device, got %#v", disks[1])
	}
}

func TestBuildResourcesUsesCirrOSDefaultUserWithoutDuplicateUserBlock(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{ID: "platform-cirros", SourceURL: "https://example.invalid/cirros.img"},
		CloudInit: &domain.CloudInitConfig{
			Username: "cirros",
			Password: "gocubsgo",
		},
	}

	resources := BuildResources("fjord-vms", "test-delete", plan)

	userData := firstBootData(t, resources)
	if strings.Contains(userData, "name: cirros") {
		t.Fatalf("expected CirrOS default user to avoid duplicate user block, got:\n%s", userData)
	}
	if !strings.Contains(userData, "    cirros:$6$") {
		t.Fatalf("expected userData to set CirrOS password, got:\n%s", userData)
	}
}

func TestBuildResourcesAddsMultusNICWhenSubnetPresent(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform", Name: "web-01", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{ID: "platform-cirros", SourceURL: "https://example.invalid/cirros.img"},
		Subnet:         &domain.Subnet{ID: "platform-app-web", NADName: "fjord-net-platform-app-web"},
	}

	resources := BuildResources("fjord-vms", "test-delete", plan)

	templateSpec := resources.VirtualMachine["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	networks := templateSpec["networks"].([]any)
	if len(networks) != 1 {
		t.Fatalf("expected exactly one network, got %#v", networks)
	}
	net0 := networks[0].(map[string]any)
	multus := net0["multus"].(map[string]any)
	if multus["networkName"] != "fjord-vms/fjord-net-platform-app-web" {
		t.Fatalf("expected multus networkName, got %#v", multus["networkName"])
	}
	// The subnet must be the pod's default network: KubeVirt only hands the gateway to the guest over DHCP
	// for the default network, so a secondary attachment leaves the VM without a default route.
	if multus["default"] != true {
		t.Fatalf("expected multus default network, got %#v", multus["default"])
	}
	ifaces := templateSpec["domain"].(map[string]any)["devices"].(map[string]any)["interfaces"].([]any)
	if len(ifaces) != 1 {
		t.Fatalf("expected one interface, got %#v", ifaces)
	}
	if _, hasBridge := ifaces[0].(map[string]any)["bridge"]; !hasBridge {
		t.Fatalf("expected bridge binding, got %#v", ifaces[0])
	}
}

func TestBuildResourcesOmitsNetworksWhenNoSubnet(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-02", ProjectID: "platform", Name: "web-02", CPU: 1, MemoryBytes: 512 * 1024 * 1024, RootDiskBytes: 2 * 1024 * 1024 * 1024},
		Image:          domain.Image{ID: "platform-cirros", SourceURL: "https://example.invalid/cirros.img"},
	}
	resources := BuildResources("fjord-vms", "test-delete", plan)
	templateSpec := resources.VirtualMachine["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	if _, hasNetworks := templateSpec["networks"]; hasNetworks {
		t.Fatalf("expected no networks block when subnet is absent")
	}
}

func TestFormatBytesNeverRoundsDown(t *testing.T) {
	const mib, gib = int64(1) << 20, int64(1) << 30
	for bytes, want := range map[int64]string{
		512 * mib:   "512Mi",
		2 * gib:     "2Gi",
		gib + gib/2: "1536Mi", // 1.5 GiB entered as a custom size
		10*gib + 1:  "10241Mi",
		1:           "1Mi",
	} {
		if got := formatBytes(bytes); got != want {
			t.Errorf("formatBytes(%d) = %s, want %s", bytes, got, want)
		}
	}
}

// A user made with /bin/sh gets dash on Ubuntu, which has no line editing: the console's Up arrow prints ^[[A.
// The user data switches the login shell to bash where the image has it, and passes the name as an argument.
func TestCloudInitSwitchesLoginShellToBashWhenPresent(t *testing.T) {
	userData := buildCloudInitUserData(domain.CloudInitConfig{Username: "dev'; rm -rf /", Password: "pw"})
	want := `runcmd:
  - ["sh", "-c", "if [ -x /bin/bash ]; then usermod -s /bin/bash -- \"$1\"; fi", "sh", "dev'; rm -rf /"]
`
	if !strings.Contains(userData, want) {
		t.Fatalf("expected runcmd\n%s\nin:\n%s", want, userData)
	}
	var parsed map[string]any
	if err := yaml.Unmarshal([]byte(userData), &parsed); err != nil {
		t.Fatalf("user data is not YAML: %v", err)
	}
	cmd := parsed["runcmd"].([]any)[0].([]any)
	if len(cmd) != 5 || cmd[4] != "dev'; rm -rf /" {
		t.Fatalf("runcmd = %#v", cmd)
	}
	var comma map[string]any
	if err := yaml.Unmarshal([]byte(buildCloudInitUserData(domain.CloudInitConfig{Username: "a, b"})), &comma); err != nil {
		t.Fatalf("user data is not YAML: %v", err)
	}
	if got := comma["runcmd"].([]any)[0].([]any)[4]; got != "a, b" {
		t.Fatalf("username arg = %#v", got)
	}
	if cirros := buildCloudInitUserData(domain.CloudInitConfig{Username: "cirros", Password: "pw"}); strings.Contains(cirros, "runcmd") {
		t.Fatalf("CirrOS default user needs no shell change:\n%s", cirros)
	}
}

// firstBootData returns the user data the VM's cloud-init disk gets from its Secret.
func firstBootData(t *testing.T, r Resources) string {
	t.Helper()
	if r.FirstBoot == nil {
		t.Fatal("no Secret with the first boot's data")
	}
	volumes := r.VirtualMachine["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["volumes"].([]any)
	ref := volumes[1].(map[string]any)["cloudInitNoCloud"].(map[string]any)["secretRef"].(map[string]any)
	metadata := r.FirstBoot["metadata"].(map[string]any)
	if ref["name"] != metadata["name"] || metadata["namespace"] != "fjord-vms" {
		t.Fatalf("the VM uses Secret %v, but it is %v", ref, metadata)
	}
	return r.FirstBoot["stringData"].(map[string]any)["userdata"].(string)
}

// Whoever may read VMs must not get their passwords with them.
func TestVirtualMachineObjectHasNoPassword(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-web-01", ProjectID: "platform"},
		CloudInit:      &domain.CloudInitConfig{Username: "dev", Password: "s3cret-pw"},
	}
	first, second := BuildResources("fjord-vms", "s", plan), BuildResources("fjord-vms", "s", plan)
	object, err := json.Marshal(first.VirtualMachine)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(object), "s3cret-pw") {
		t.Errorf("the VM has the password: %s", object)
	}
	// The Secret of a deleted VM may still be there when one of the same name is made.
	if a, b := first.FirstBoot["metadata"].(map[string]any)["name"], second.FirstBoot["metadata"].(map[string]any)["name"]; a == b {
		t.Errorf("two VMs of one name share the Secret name %v", a)
	}
	plan.CloudInit = nil
	if r := BuildResources("fjord-vms", "s", plan); r.FirstBoot != nil {
		t.Errorf("a Secret without anything to put in: %v", r.FirstBoot)
	}
}

// The Secret holds what the VM needs to check a password, not the password.
func TestFirstBootDataHasOnlyAHashOfThePassword(t *testing.T) {
	const password = `s3cret: "pw" $6$ 한글`
	hashOf := func() string {
		data := buildCloudInitUserData(domain.CloudInitConfig{Username: "dev", Password: " " + password + "\n"})
		if strings.Contains(data, "s3cret") {
			t.Fatalf("the password is in\n%s", data)
		}
		var parsed struct {
			Chpasswd struct{ List string }
		}
		if err := yaml.Unmarshal([]byte(data), &parsed); err != nil {
			t.Fatal(err)
		}
		user, hash, _ := strings.Cut(strings.TrimSpace(parsed.Chpasswd.List), ":")
		// How cloud-init tells a hash from a password (cc_set_passwords.py), which it would otherwise set as it is.
		if user != "dev" || !regexp.MustCompile(`^\$(1|2a|2y|5|6)(\$.+){2}`).MatchString(hash) || strings.Contains(hash, ":") {
			t.Fatalf("cloud-init takes no hash from %q", parsed.Chpasswd.List)
		}
		return hash
	}
	first, second := hashOf(), hashOf()
	if first == second {
		t.Error("the same password gives the same hash twice: no salt")
	}
	if err := sha512_crypt.New().Verify(first, []byte(password)); err != nil {
		t.Errorf("%s: %v", first, err)
	}
}

// What openssl passwd -6 makes of the same: guests check with their own crypt.
func TestPasswordHashIsWhatGuestsExpect(t *testing.T) {
	for salt, want := range map[string]string{
		"$6$saltstring":              "$6$saltstring$svn8UoSVapNtMuq1ukKS4tPQd8iKwSMHWjl/O817G3uBnIFNjnQJuesI68u4OTLiBFdcbYEdFCoEOfaS35inz1",
		"$6$rounds=10000$saltstring": "$6$rounds=10000$saltstring$buk9gc9MDdd3Z11.ZzxK8sKnFNbxNdTnCf.XHjjiTHcgFuFgkKvBQPLIaUn4Ixl3TLN8ZgCk52MPgbWjATwhH0",
	} {
		if got, err := sha512_crypt.New().Generate([]byte("Hello world!"), []byte(salt)); err != nil || got != want {
			t.Errorf("%s: %v %s, want %s", salt, err, got, want)
		}
	}
}

func TestCloudInitAllowsPasswordLoginOnlyWithAPassword(t *testing.T) {
	key := buildCloudInitUserData(domain.CloudInitConfig{Username: "dev", SSHPublicKey: "ssh-ed25519 AAAA dev"})
	if !strings.Contains(key, "ssh_pwauth: false\n") || strings.Contains(key, "lock_passwd: false") {
		t.Errorf("without a password:\n%s", key)
	}
	password := buildCloudInitUserData(domain.CloudInitConfig{Username: "dev", Password: "pw"})
	if !strings.Contains(password, "ssh_pwauth: true\n") || !strings.Contains(password, "lock_passwd: false") {
		t.Errorf("with a password:\n%s", password)
	}
}

// Asked to, the first boot sets up each new volume, found by its serial, in a window from the time it was asked.
func TestFirstBootSetsUpVolumesWhenAsked(t *testing.T) {
	plan := domain.VirtualMachineProvisioningPlan{
		VirtualMachine: domain.VirtualMachine{ID: "platform-db", ProjectID: "platform"},
		CloudInit:      &domain.CloudInitConfig{Username: "dev"},
		Volumes:        []domain.Volume{{ID: "platform-data", Name: "data"}, {ID: "platform-old", Name: "old", SourceSnapshotID: "s"}},
	}
	if data := firstBootData(t, BuildResources("fjord-vms", "s", plan)); strings.Contains(data, "fjord volume") {
		t.Fatal("volumes set up without being asked")
	}
	plan.MountVolumes = true
	data := firstBootData(t, BuildResources("fjord-vms", "s", plan))
	var parsed struct {
		Runcmd [][]string `yaml:"runcmd"`
	}
	if err := yaml.Unmarshal([]byte(data), &parsed); err != nil {
		t.Fatal(err)
	}
	var setups [][]string
	for _, c := range parsed.Runcmd {
		if len(c) == 9 && c[2] == volumeSetupScript {
			setups = append(setups, c[4:])
		}
	}
	if len(setups) != 2 || setups[0][0] != VolumeDevicePath("platform-data") || setups[0][1] != "/mnt/data" || setups[0][2] != "1" ||
		setups[1][0] != VolumeDevicePath("platform-old") || setups[1][2] != "0" {
		t.Fatalf("setups %v", setups)
	}
	from, _ := strconv.ParseInt(setups[0][3], 10, 64)
	until, _ := strconv.ParseInt(setups[0][4], 10, 64)
	if now := time.Now().Unix(); from > now-int64(volumeClockSlack.Seconds())+5 || until < now+int64(volumeFormatWindow.Seconds())-5 || until > now+int64(volumeFormatWindow.Seconds())+5 {
		t.Fatalf("window %d..%d around %d", from, until, now)
	}
	// The user's own command stays.
	if !strings.Contains(data, "usermod") {
		t.Fatal("the shell command for the user went")
	}
}

// With no user, password or key the image's own accounts are left as they are: the image's cloud.cfg would make its
// default user and lock its password (users: [default], lock_passwd: True on Ubuntu), which a VM made from another
// VM's image needs, and may turn password login off (ssh_pwauth: false on Rocky 9). users: [] and ssh_pwauth: null
// override both, leaving them as the image has them.
func TestFirstBootWithNoAccountLeavesTheImagesAccounts(t *testing.T) {
	data := buildCloudInitUserData(domain.CloudInitConfig{}, []string{`["true"]`})
	var parsed map[string]any
	if err := yaml.Unmarshal([]byte(data), &parsed); err != nil {
		t.Fatal(err)
	}
	if users, ok := parsed["users"].([]any); !ok || len(users) != 0 {
		t.Errorf("users %#v, want []", parsed["users"])
	}
	if v, ok := parsed["ssh_pwauth"]; !ok || v != nil {
		t.Errorf("ssh_pwauth %#v (set %v), want null:\n%s", v, ok, data)
	}
	if _, ok := parsed["chpasswd"]; ok {
		t.Errorf("chpasswd is set:\n%s", data)
	}
	if runcmd, _ := parsed["runcmd"].([]any); len(runcmd) != 1 {
		t.Errorf("runcmd %v, want the volume command alone", parsed["runcmd"])
	}
	// Any one of them, and the VM's account is made as before.
	for _, c := range []domain.CloudInitConfig{{Username: "dev"}, {Password: "pw"}, {SSHPublicKey: "ssh-ed25519 AAAA k"}} {
		if d := buildCloudInitUserData(c); !strings.Contains(d, "  - default\n") || !strings.Contains(d, "ssh_pwauth:") {
			t.Errorf("%+v:\n%s", c, d)
		}
	}
}

// What is typed as the SSH key ends up in the user's keys as it is, and nowhere else in the user data.
func TestCloudInitTakesSSHKeysAsTheyAre(t *testing.T) {
	for name, c := range map[string]struct {
		typed string
		want  []any
	}{
		"plain":                  {"ssh-ed25519 AAAAone me@home", []any{"ssh-ed25519 AAAAone me@home"}},
		"comment with a colon":   {"ssh-ed25519 AAAAone work: laptop", []any{"ssh-ed25519 AAAAone work: laptop"}},
		"comment with a hash":    {`ssh-ed25519 AAAAone me #2 "x" 'y' \n {a} [b] <c> & 한글`, []any{`ssh-ed25519 AAAAone me #2 "x" 'y' \n {a} [b] <c> & 한글`}},
		"options":                {`from="10.0.0.0/8",no-pty ssh-rsa AAAAone me`, []any{`from="10.0.0.0/8",no-pty ssh-rsa AAAAone me`}},
		"a key per line":         {"ssh-ed25519 AAAAone me@home\r\n\r\n  ecdsa-sha2-nistp256 AAAAtwo me@work\nsk-ssh-ed25519@openssh.com AAAAthree\n", []any{"ssh-ed25519 AAAAone me@home", "ecdsa-sha2-nistp256 AAAAtwo me@work", "sk-ssh-ed25519@openssh.com AAAAthree"}},
		"one key wrapped":        {"ssh-rsa AAAAone\ntwo/three+\nfour== me@home", []any{"ssh-rsa AAAAonetwo/three+four== me@home"}},
		"YAML's other line ends": {"ssh-ed25519 AAAAone a\u0085runcmd: [x]\u2028b\u2029c", []any{"ssh-ed25519 AAAAone a\u0085runcmd: [x]\u2028b\u2029c"}},
		"control characters":     {"ssh-ed25519 AAAAone a\x7f\x1b\tb", []any{"ssh-ed25519 AAAAone a\x7f\x1b\tb"}},
		"more settings":          {"ssh-ed25519 AAAAone a\nruncmd:\n  - reboot", []any{"ssh-ed25519 AAAAone aruncmd:- reboot"}},
	} {
		t.Run(name, func(t *testing.T) {
			data := buildCloudInitUserData(domain.CloudInitConfig{Username: "dev", SSHPublicKey: c.typed})
			if strings.ContainsFunc(data, func(r rune) bool { return r > '~' || r < ' ' && r != '\n' }) {
				t.Errorf("what cloud-init may refuse is not escaped: %q", data)
			}
			var parsed map[string]any
			if err := yaml.Unmarshal([]byte(data), &parsed); err != nil {
				t.Fatalf("not YAML: %v\n%s", err, data)
			}
			user := parsed["users"].([]any)[1].(map[string]any)
			if got := user["ssh_authorized_keys"]; !reflect.DeepEqual(got, c.want) {
				t.Errorf("keys = %#v, want %#v", got, c.want)
			}
			if commands := parsed["runcmd"].([]any); len(commands) != 1 {
				t.Errorf("runcmd = %#v", commands)
			}
		})
	}
}
