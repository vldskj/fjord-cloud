package kubevirt

import (
	"crypto/rand"
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/GehirnInc/crypt/sha512_crypt"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

type Resources struct {
	DataVolume     map[string]any
	VirtualMachine map[string]any
	// FirstBoot is the Secret with what cloud-init sets up in the VM, its password included; nil without any.
	FirstBoot map[string]any
	// CDROMs are the DataVolumes of an ISO install's CD-ROMs, cloned from the ISOs' caches; made before the VM.
	CDROMs []map[string]any
}

// CDROMName names the DataVolume in a VM's CD-ROM: 0 holds the install ISO, 1 the driver ISO.
func CDROMName(vmID string, index int) string {
	return fmt.Sprintf("%s-cdrom-%d", vmID, index)
}

func cdromDiskName(index int) string {
	return fmt.Sprintf("cdrom-%d", index)
}

func BuildResources(namespace string, storageClassName string, plan domain.VirtualMachineProvisioningPlan) Resources {
	vmName := plan.VirtualMachine.ID
	dataVolumeName := RootDiskName(vmName, plan.VirtualMachine.RootDiskGeneration)

	dataVolume := map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1",
		"kind":       "DataVolume",
		"metadata": map[string]any{
			"name":      dataVolumeName,
			"namespace": namespace,
			"labels":    labels(plan),
		},
		"spec": map[string]any{
			"source": rootDiskSource(namespace, plan),
			"pvc": map[string]any{
				"accessModes": []any{"ReadWriteOnce"},
				"resources": map[string]any{
					"requests": map[string]any{
						"storage": formatBytes(plan.VirtualMachine.RootDiskBytes),
					},
				},
				"storageClassName": storageClassName,
			},
		},
	}

	vm := map[string]any{
		"apiVersion": "kubevirt.io/v1",
		"kind":       "VirtualMachine",
		"metadata": map[string]any{
			"name":      vmName,
			"namespace": namespace,
			"labels":    labels(plan),
		},
		"spec": map[string]any{
			"runStrategy": runStrategy(plan),
			"template": map[string]any{
				"metadata": map[string]any{
					"labels": labels(plan),
				},
				"spec": map[string]any{
					"domain": map[string]any{
						"cpu": map[string]any{
							"cores": int64(plan.VirtualMachine.CPU),
						},
						"devices": map[string]any{
							"disks": []any{
								map[string]any{
									"name": "rootdisk",
									"disk": map[string]any{"bus": "virtio"},
								},
							},
						},
						"resources": map[string]any{
							"requests": map[string]any{
								"memory": formatBytes(plan.VirtualMachine.MemoryBytes),
							},
						},
					},
					"volumes": []any{
						map[string]any{
							"name":       "rootdisk",
							"dataVolume": map[string]any{"name": dataVolumeName},
						},
					},
				},
			},
		},
	}

	if name := plan.VirtualMachine.GuestHostname; name != "" && len(validation.IsDNS1123Label(name)) == 0 {
		// cloud-init names the guest after the VM's host name at every boot, and leaves it alone when it is the one
		// it set last: the restored guest keeps its name, and one its user gave it.
		vm["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)["hostname"] = name
	}
	if plan.Subnet != nil {
		applyMultusNetwork(vm, namespace, *plan.Subnet)
		annotations := map[string]any{}
		if len(plan.SecurityGroups) > 0 || plan.NetworkGuard {
			maps.Copy(annotations, securityGroupAnnotations(namespace, *plan.Subnet, plan.SecurityGroups, plan.NetworkGuard)["annotations"].(map[string]any))
			maps.DeleteFunc(annotations, func(_ string, value any) bool { return value == nil })
		}
		if plan.PrivateIP != "" {
			maps.Copy(annotations, chosenIPAnnotations(namespace, *plan.Subnet, plan.PrivateIP))
		}
		if len(annotations) > 0 {
			vm["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)["annotations"] = annotations
		}
	}
	userData := ""
	switch {
	case plan.FromBackup && plan.VirtualMachine.OSType == "linux":
		userData = newInstanceUserData
	case plan.CloudInit != nil && plan.InstallISO == nil && !plan.FromBackup:
		userData = buildCloudInitUserData(*plan.CloudInit, firstBootVolumeCommands(plan))
	}
	var firstBoot map[string]any
	if userData != "" {
		firstBoot = map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				// A deleted VM's Secret goes a moment later than the VM, so one of the same name needs another.
				"name":      vmName + "-first-boot-" + strings.ToLower(rand.Text()[:8]),
				"namespace": namespace,
				"labels":    labels(plan),
			},
			"immutable":  true,
			"stringData": map[string]any{"userdata": userData},
		}
		applyCloudInit(vm, firstBoot)
	}
	var cdroms []map[string]any
	if plan.InstallISO != nil {
		// The blank root disk boots first, so a finished install starts from it; until then the installer starts.
		spec := templateSpec(vm)
		devices := spec["domain"].(map[string]any)["devices"].(map[string]any)
		devices["disks"].([]any)[0].(map[string]any)["bootOrder"] = int64(1)
		for index, iso := range []*domain.Image{plan.InstallISO, plan.DriverISO} {
			if iso == nil {
				continue
			}
			disk := map[string]any{"name": cdromDiskName(index), "cdrom": map[string]any{"bus": "sata"}}
			if index == 0 {
				disk["bootOrder"] = int64(2)
			}
			devices["disks"] = append(devices["disks"].([]any), disk)
			spec["volumes"] = append(spec["volumes"].([]any), map[string]any{
				"name":       cdromDiskName(index),
				"dataVolume": map[string]any{"name": CDROMName(vmName, index)},
			})
			cdroms = append(cdroms, buildCDROMDataVolume(namespace, storageClassName, plan, index, *iso))
		}
	}
	applyFirmware(vm, plan.VirtualMachine.Firmware, plan.VirtualMachine.OSType)
	for _, v := range plan.Volumes {
		AttachVolumeToSpec(vm, v)
	}

	return Resources{
		DataVolume:     dataVolume,
		VirtualMachine: vm,
		CDROMs:         cdroms,
		FirstBoot:      firstBoot,
	}
}

// buildCDROMDataVolume clones an ISO's cache into a CD-ROM of the VM, as large as the cache, since a clone
// cannot be smaller than its source.
func buildCDROMDataVolume(namespace, storageClassName string, plan domain.VirtualMachineProvisioningPlan, index int, iso domain.Image) map[string]any {
	return map[string]any{
		"apiVersion": "cdi.kubevirt.io/v1beta1",
		"kind":       "DataVolume",
		"metadata": map[string]any{
			"name":      CDROMName(plan.VirtualMachine.ID, index),
			"namespace": namespace,
			"labels":    labels(plan),
		},
		"spec": map[string]any{
			"source": map[string]any{"pvc": map[string]any{"namespace": namespace, "name": iso.CacheVolume}},
			"pvc": map[string]any{
				"accessModes":      []any{"ReadWriteOnce"},
				"resources":        map[string]any{"requests": map[string]any{"storage": formatBytes(imageCacheBytes(iso))}},
				"storageClassName": storageClassName,
			},
		},
	}
}

// applyFirmware sets what a VM boots with. UEFI boots with Secure Boot and SMM, and keeps its variables and TPM
// between boots (KubeVirt needs vmStateStorageClass for that). Windows gets the Hyper-V features and clock of
// KubeVirt's Windows preferences (common-instancetypes acc0bf2 preferences/components/hyperv/hyperv.yaml), a
// tablet so the pointer follows the screen console, and an hour to shut down, since it installs updates then.
func applyFirmware(vm map[string]any, firmware, osType string) {
	spec := templateSpec(vm)
	d := spec["domain"].(map[string]any)
	devices := d["devices"].(map[string]any)
	if firmware == domain.FirmwareEFI {
		d["firmware"] = map[string]any{"bootloader": map[string]any{"efi": map[string]any{"secureBoot": true, "persistent": true}}}
		d["features"] = map[string]any{"smm": map[string]any{"enabled": true}}
		devices["tpm"] = map[string]any{"persistent": true}
	}
	if osType != "windows" {
		return
	}
	features, _ := d["features"].(map[string]any)
	if features == nil {
		features = map[string]any{}
		d["features"] = features
	}
	features["acpi"], features["apic"] = map[string]any{}, map[string]any{}
	on := map[string]any{}
	features["hyperv"] = map[string]any{"relaxed": on, "vapic": on, "vpindex": on, "spinlocks": map[string]any{"spinlocks": int64(8191)},
		"synic": on, "synictimer": map[string]any{"direct": on}, "tlbflush": on, "frequencies": on, "reenlightenment": on, "ipi": on,
		"runtime": on, "reset": on}
	d["clock"] = map[string]any{
		"utc": map[string]any{},
		"timer": map[string]any{
			"hpet":   map[string]any{"present": false},
			"pit":    map[string]any{"tickPolicy": "delay"},
			"rtc":    map[string]any{"tickPolicy": "catchup"},
			"hyperv": map[string]any{},
		},
	}
	devices["inputs"] = []any{map[string]any{"name": "tablet", "type": "tablet", "bus": "usb"}}
	spec["terminationGracePeriodSeconds"] = int64(3600)
}

// imageCacheBytes is the size the image's cache volume was made with (BuildImageCacheDataVolume).
func imageCacheBytes(image domain.Image) int64 {
	if image.MinRootDiskBytes != nil {
		return domain.ImageCacheBytes(*image.MinRootDiskBytes)
	}
	return int64(1) << 30
}

// newInstanceUserData is the user data of a Linux VM made from a backup. Its new disk makes cloud-init take it for a new
// instance, which writes the network again for the VM's new network card. Of the modules, only those that run at every
// boot of the VM backed up and change nothing of it are kept, at this boot and the next ones: the root partition and its
// file system grow with the disk, and the user's own scripts for each boot run. Those set up for a new instance are left
// out, so that accounts, passwords, SSH keys, the host's keys and its volumes stay as backed up; its name stays through
// the VM's host name. bootcmd is left out too, though it runs at every boot: what it runs once for each instance would
// run again on the restored disk. User data comes before /etc/cloud/cloud.cfg, and the module lists are read after it.
const newInstanceUserData = `#cloud-config
cloud_init_modules: [growpart, resizefs]
cloud_config_modules: []
cloud_final_modules: [scripts_per_boot]
`

// applyCloudInit gives the VM a disk with the user data of a Secret. In the VM itself everybody who may read VMs
// would see the password.
func applyCloudInit(vm map[string]any, firstBoot map[string]any) {
	templateSpec := vm["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	devices := templateSpec["domain"].(map[string]any)["devices"].(map[string]any)
	disks := devices["disks"].([]any)
	devices["disks"] = append(disks, map[string]any{
		"name": "cloudinitdisk",
		"disk": map[string]any{"bus": "virtio"},
	})
	volumes := templateSpec["volumes"].([]any)
	templateSpec["volumes"] = append(volumes, map[string]any{
		"name": "cloudinitdisk",
		"cloudInitNoCloud": map[string]any{
			"secretRef": map[string]any{"name": firstBoot["metadata"].(map[string]any)["name"]},
		},
	})
}

// firstBootVolumeCommands are the runcmd entries that set up the plan's volumes, when asked to.
func firstBootVolumeCommands(plan domain.VirtualMachineProvisioningPlan) []string {
	if !plan.MountVolumes {
		return nil
	}
	return volumeSetupCommands(plan.Volumes, time.Now())
}

// buildCloudInitUserData builds the user data; commands are more runcmd entries, each a YAML flow list.
func buildCloudInitUserData(cloudInit domain.CloudInitConfig, commands ...[]string) string {
	username := sanitizeCloudInitLine(cloudInit.Username)
	password := sanitizeCloudInitLine(cloudInit.Password)
	sshKeys := strings.FieldsFunc(cloudInit.SSHPublicKey, func(r rune) bool { return r == '\n' || r == '\r' })
	var b strings.Builder
	b.WriteString("#cloud-config\n")
	var runcmd []string
	if username == "" && password == "" && len(sshKeys) == 0 {
		// No account asked for: the image's own stay as they are. Its cloud.cfg would make its default user and lock
		// that one's password (Ubuntu: users: [default], lock_passwd: True), which a VM made from another VM's image
		// still logs in with, and may turn sshd's password login off (Rocky 9: ssh_pwauth: false); null leaves it as
		// the image has it. cloud-init 26.2's schema calls null invalid and reports it, but goes by it.
		b.WriteString("users: []\nssh_pwauth: null\n")
		return withRuncmd(&b, nil, commands)
	}
	if username == "" {
		username = domain.DefaultUsername
	}
	b.WriteString("users:\n")
	b.WriteString("  - default\n")
	fmt.Fprintf(&b, "  - name: %s\n", username)
	b.WriteString("    sudo: ALL=(ALL) NOPASSWD:ALL\n")
	b.WriteString("    shell: /bin/sh\n")
	if password != "" {
		b.WriteString("    lock_passwd: false\n")
	}
	if len(sshKeys) > 0 {
		b.WriteString("    ssh_authorized_keys:\n")
		for _, key := range sshKeys {
			// Go's escapes are YAML's too. PyYAML, which cloud-init reads this with, refuses all of it over a
			// control character, and takes U+0085 for the end of a line.
			fmt.Fprintf(&b, "      - %s\n", strconv.QuoteToASCII(key))
		}
	}
	fmt.Fprintf(&b, "ssh_pwauth: %t\n", password != "")
	if password != "" {
		b.WriteString("chpasswd:\n")
		b.WriteString("  expire: false\n")
		b.WriteString("  list: |\n")
		fmt.Fprintf(&b, "    %s:%s\n", username, passwordHash(password))
	}
	// useradd falls back to /bin/sh, which is dash on Ubuntu and Debian: no line editing, so the console's
	// arrow keys print escape codes. Use bash where the image has it. The name reaches the script only as $1
	// (cloud-init quotes each list element); JSON strings are valid YAML flow scalars.
	args := []string{"sh", "-c", `if [ -x /bin/bash ]; then usermod -s /bin/bash -- "$1"; fi`, "sh", username}
	quoted := make([]string, len(args))
	for i, arg := range args {
		q, _ := json.Marshal(arg)
		quoted[i] = string(q)
	}
	runcmd = append(runcmd, "["+strings.Join(quoted, ", ")+"]")
	return withRuncmd(&b, runcmd, commands)
}

// withRuncmd ends user data with its runcmd, runcmd and then commands, each a YAML flow list.
func withRuncmd(b *strings.Builder, runcmd []string, commands [][]string) string {
	for _, more := range commands {
		runcmd = append(runcmd, more...)
	}
	if len(runcmd) > 0 {
		b.WriteString("runcmd:\n")
		for _, c := range runcmd {
			fmt.Fprintf(b, "  - %s\n", c)
		}
	}
	return b.String()
}

// passwordHash is a password as /etc/shadow has it (SHA-512 crypt), which cloud-init takes in place of one. Whoever
// reads the Secret or its backup then has to guess it.
func passwordHash(password string) string {
	// 20 times the usual rounds, so that a guess costs as much more. A login in a small VM still takes no time.
	hash, err := sha512_crypt.New().Generate([]byte(password), []byte("$6$rounds=100000$"+rand.Text()[:16]))
	if err != nil {
		panic(err) // only for a salt that is none
	}
	return hash
}

func sanitizeCloudInitLine(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "\r", "")
	value = strings.ReplaceAll(value, "\n", "")
	return value
}

func applyMultusNetwork(vm map[string]any, namespace string, subnet domain.Subnet) {
	templateSpec := vm["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	// default: the subnet replaces the cluster pod network as the launcher pod's eth0. KubeVirt's DHCP only
	// hands the guest a gateway for the default network; as a secondary network the VM would get no route
	// out of its own subnet.
	templateSpec["networks"] = []any{
		map[string]any{
			"name": "net1",
			"multus": map[string]any{
				"networkName": namespace + "/" + subnet.NADName,
				"default":     true,
			},
		},
	}
	devices := templateSpec["domain"].(map[string]any)["devices"].(map[string]any)
	devices["interfaces"] = []any{
		map[string]any{
			"name":   "net1",
			"bridge": map[string]any{},
		},
	}
}

// applyDNSServers replaces the launcher pod's resolv.conf, which KubeVirt passes to the guest over DHCP.
// Names without a dot are also looked up in the search domains.
func applyDNSServers(vm map[string]any, servers []string, search ...string) {
	templateSpec := vm["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	nameservers := make([]any, 0, len(servers))
	for _, server := range servers {
		nameservers = append(nameservers, server)
	}
	templateSpec["dnsPolicy"] = "None"
	config := map[string]any{"nameservers": nameservers}
	if len(search) > 0 {
		domains := make([]any, 0, len(search))
		for _, d := range search {
			domains = append(domains, d)
		}
		config["searches"] = domains
	}
	templateSpec["dnsConfig"] = config
}

// runStrategy starts a new VM at once, but for one made from a backup: its disks are filled before it may start.
func runStrategy(plan domain.VirtualMachineProvisioningPlan) string {
	if plan.FromBackup {
		return "Halted"
	}
	return "Always"
}

// rootDiskSource clones the image's cache when it is ready and downloads the image URL otherwise, and leaves blank
// a disk an ISO installs onto or a backup fills.
func rootDiskSource(namespace string, plan domain.VirtualMachineProvisioningPlan) map[string]any {
	if plan.InstallISO != nil || plan.FromBackup {
		return map[string]any{"blank": map[string]any{}}
	}
	image := plan.Image
	if image.CacheStatus == domain.ImageCacheReady && image.CacheVolume != "" {
		return map[string]any{"pvc": map[string]any{"namespace": namespace, "name": image.CacheVolume}}
	}
	return map[string]any{"http": map[string]any{"url": image.SourceURL}}
}

func BuildDeleteResources(namespace string, vm domain.VirtualMachine) Resources {
	return Resources{
		VirtualMachine: map[string]any{
			"apiVersion": "kubevirt.io/v1",
			"kind":       "VirtualMachine",
			"metadata": map[string]any{
				"name":      vm.ID,
				"namespace": namespace,
			},
		},
		DataVolume: map[string]any{
			"apiVersion": "cdi.kubevirt.io/v1beta1",
			"kind":       "DataVolume",
			"metadata": map[string]any{
				"name":      RootDiskName(vm.ID, vm.RootDiskGeneration),
				"namespace": namespace,
			},
		},
	}
}

func labels(plan domain.VirtualMachineProvisioningPlan) map[string]any {
	return map[string]any{
		"app.kubernetes.io/name":       "fjord",
		"app.kubernetes.io/managed-by": "fjord",
		"fjord-cloud.io/project":       plan.VirtualMachine.ProjectID,
		"fjord-cloud.io/vm-id":         plan.VirtualMachine.ID,
	}
}

// formatBytes writes a size as a Kubernetes quantity, never smaller than the size: whole GiB as Gi, anything
// else rounded up to the next MiB. A VM must get at least the memory and disk it was created with, and a disk
// cloned from an image cache cannot be smaller than the cache.
func formatBytes(bytes int64) string {
	const mib, gib = int64(1) << 20, int64(1) << 30
	if bytes > 0 && bytes%gib == 0 {
		return fmt.Sprintf("%dGi", bytes/gib)
	}
	n := (bytes + mib - 1) / mib
	if n < 1 {
		n = 1
	}
	return fmt.Sprintf("%dMi", n)
}
