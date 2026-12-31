package kubevirt

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
)

type StatusReader struct {
	namespace        string
	storageClassName string
	client           dynamic.Interface
	// pods reads load balancer pods and their logs, which the dynamic client cannot.
	pods kubernetes.Interface
	// backups is the CronJob that backs up the database, as "namespace/name"; empty when there is none.
	backups string
	// containers is the namespace of users' containers; empty when there are none.
	podNamespaces []string // see UsePodsIn
	leases        leaseWatch
	names         hostNames
	shares        storageShares
	// shared are the listings that requests of the same moment share.
	shared sharedLists

	// What growthSettings read last, and when.
	settingsMu   sync.Mutex
	settingsRead time.Time
	// settingsReading is closed when the read under way ends; nil when none is.
	settingsReading chan struct{}
	settingsErr     error
	growable        bool
	overhead        float64
	overheadErr     error
}

// UseBackups names the CronJob that backs up the database, as "namespace/name", for GetPreflight.
func (r *StatusReader) UseBackups(cronJob string) { r.backups = cronJob }

func NewStatusReader(namespace string, storageClassName string, client dynamic.Interface) *StatusReader {
	return &StatusReader{namespace: namespace, storageClassName: storageClassName, client: client}
}

func NewDynamicStatusReader(namespace string, storageClassName string, kubeconfigPath string) (*StatusReader, error) {
	cfg, err := buildRESTConfig(kubeconfigPath)
	if err != nil {
		return nil, err
	}
	// Listing load balancers takes two requests for each, and client-go allows 5 a second by default.
	cfg.QPS, cfg.Burst = 50, 100
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	reader := NewStatusReader(namespace, storageClassName, client)
	reader.pods, err = kubernetes.NewForConfig(cfg)
	return reader, err
}

var (
	virtualMachines   = schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}
	dataVolumes       = schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}
	persistentVolumes = schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
)

// together reads several things at the same time: one after the other they add up on a slow cluster.
func together(reads ...func()) {
	var wg crash.Group
	for _, read := range reads {
		wg.Go(read)
	}
	wg.Wait()
}

// find is get for one that need not be there: it is nil then.
func (r *StatusReader) find(ctx context.Context, gvr schema.GroupVersionResource, name string) (*unstructured.Unstructured, error) {
	object, err := r.get(ctx, gvr, name)
	if err != nil {
		if apierrors.IsNotFound(err) {
			err = nil
		}
		return nil, err
	}
	return object, nil
}

// vmObjects are what a VM's status is worked out from.
type vmObjects struct {
	vm, vmi, dv *unstructured.Unstructured
}

// readVM reads them, and does others at the same time.
func (r *StatusReader) readVM(ctx context.Context, vm domain.VirtualMachine, others ...func()) (vmObjects, error) {
	var found vmObjects
	var errs [3]error
	together(append(others,
		func() { found.vm, errs[0] = r.find(ctx, virtualMachines, vm.ID) },
		func() { found.vmi, errs[1] = r.find(ctx, vmInstances, vm.ID) },
		func() { found.dv, errs[2] = r.find(ctx, dataVolumes, RootDiskName(vm.ID, vm.RootDiskGeneration)) },
	)...)
	return found, errors.Join(errs[:]...)
}

func (r *StatusReader) GetVirtualMachineStatus(ctx context.Context, vm domain.VirtualMachine) (string, error) {
	if r == nil || r.client == nil {
		return vm.Status, nil
	}
	found, err := r.readVM(ctx, vm)
	if err != nil {
		return vm.Status, err
	}
	status := runtimeStatus(found.vm, found.vmi, found.dv)
	if status == "Importing" {
		disk := RootDiskName(vm.ID, vm.RootDiskGeneration)
		pvc, err := r.find(ctx, persistentVolumes, disk)
		if err != nil {
			return status, err
		}
		importEvents, err := r.listImportEvents(ctx, disk, found.dv, pvc)
		if err != nil {
			return status, err
		}
		if importFailure(importEvents) != "" || dataVolumeFailed(found.dv) {
			return "Failed", nil
		}
	}
	return status, nil
}

// VirtualMachineConsoleOpen says whether a VM's console can be opened. It reads only what its status is told from, so
// slow events or claims do not hold a console back, and a CD-ROM copy that failed, which fails the VM on its page,
// does not close a running VM's console.
func (r *StatusReader) VirtualMachineConsoleOpen(ctx context.Context, vm domain.VirtualMachine) (bool, error) {
	if r == nil || r.client == nil {
		return vm.Status == "Running", nil
	}
	found, err := r.readVM(ctx, vm)
	if err != nil {
		return false, err
	}
	return consoleOpen(runtimeStatus(found.vm, found.vmi, found.dv), statusField(found.vmi, "phase")), nil
}

// GetVirtualMachineDetail reads a VM for its page. It fails when the status cannot be told. What else could not be read
// is left out and StateUnread set; Events is nil then, as none would mean that there are none.
func (r *StatusReader) GetVirtualMachineDetail(ctx context.Context, vm domain.VirtualMachine) (domain.VirtualMachineDetail, error) {
	if r == nil || r.client == nil {
		return domain.VirtualMachineDetail{VirtualMachine: vm, RuntimeStatus: vm.Status}, nil
	}
	disk := RootDiskName(vm.ID, vm.RootDiskGeneration)
	names := cdromNames(vm)
	var pvc *unstructured.Unstructured
	var events []*unstructured.Unstructured
	var pvcErr, eventsErr error
	cdroms, cdromErrs := make([]*unstructured.Unstructured, len(names)), make([]error, len(names))
	others := []func(){
		func() { pvc, pvcErr = r.find(ctx, persistentVolumes, disk) },
		func() { events, eventsErr = r.listEvents(ctx, vm.ID) },
	}
	for i, name := range names {
		others = append(others, func() { cdroms[i], cdromErrs[i] = r.find(ctx, dataVolumes, name) })
	}
	found, err := r.readVM(ctx, vm, others...)
	if err != nil {
		return domain.VirtualMachineDetail{VirtualMachine: vm, RuntimeStatus: vm.Status}, err
	}

	// Why a copy does not get on is asked only of one that is under way.
	var importEvents []*unstructured.Unstructured
	var importErr error
	var copies []func()
	if runtimeStatus(found.vm, found.vmi, found.dv) == "Importing" {
		copies = append(copies, func() { importEvents, importErr = r.listImportEvents(ctx, disk, found.dv, pvc) })
	}
	cdromEvents := make([][]*unstructured.Unstructured, len(names))
	for i, name := range names {
		if cdroms[i] != nil && !dataVolumeDone(cdroms[i]) {
			copies = append(copies, func() { cdromEvents[i], cdromErrs[i] = r.listImportEvents(ctx, name, cdroms[i], nil) })
		}
	}
	together(copies...)

	detail := runtimeDetail(vm, found.vm, found.vmi, found.dv, pvc, events, importEvents)
	r.rootDiskGrowthWhereDisksGrow(ctx, &detail)
	for i := range names {
		applyCDROMState(&detail, cdroms[i], cdromEvents[i])
	}
	var diskErr error
	switch detail.RuntimeStatus {
	case "Failed", "Importing", "Provisioning":
		if detail.FailedDisk, diskErr = r.failedDiskOf(ctx, found.vm); detail.FailedDisk != nil {
			detail.RuntimeStatus = "Failed"
		}
	}
	if eventsErr != nil {
		detail.Events = nil
	}
	if err := errors.Join(append(cdromErrs, pvcErr, eventsErr, importErr, diskErr)...); err != nil {
		log.Printf("read what belongs to VM %s: %v", vm.ID, err)
		detail.StateUnread = true
	}
	return detail, nil
}

// cdromNames names the DataVolumes in the VM's CD-ROMs that are still attached.
func cdromNames(vm domain.VirtualMachine) []string {
	var names []string
	if vm.InstallISOAttached {
		names = append(names, CDROMName(vm.ID, 0))
	}
	if vm.DriverISOImageID != "" {
		names = append(names, CDROMName(vm.ID, 1))
	}
	return names
}

func dataVolumeDone(dv *unstructured.Unstructured) bool {
	return statusField(dv, "phase") == "Succeeded"
}

// applyCDROMState says why a VM waits for a CD-ROM that is still being copied from its ISO: the copy's latest
// warning, or its error when the copy is not going to succeed.
func applyCDROMState(detail *domain.VirtualMachineDetail, cdrom *unstructured.Unstructured, events []*unstructured.Unstructured) {
	if cdrom == nil || dataVolumeDone(cdrom) || detail.RuntimeStatus == "Stopped" {
		return
	}
	if failure := importFailure(events); failure != "" {
		detail.RuntimeStatus, detail.FailureReason, detail.FailureMessage = "Failed", "CDROMFailed", failure
		return
	}
	switch detail.RuntimeStatus {
	case "Failed", "Running", "Stopping", "Paused":
		return
	}
	detail.RuntimeStatus = "Importing"
	if detail.FailureReason != "" {
		return
	}
	var latest string
	for _, event := range events {
		if timestamp := stringField(event, "lastTimestamp"); detail.FailureMessage == "" || timestamp >= latest {
			detail.FailureReason, detail.FailureMessage, latest = "CDROMNotReady", stringField(event, "message"), timestamp
		}
	}
}

func (r *StatusReader) get(ctx context.Context, gvr schema.GroupVersionResource, name string) (*unstructured.Unstructured, error) {
	return r.client.Resource(gvr).Namespace(r.namespace).Get(ctx, name, v1.GetOptions{})
}

func (r *StatusReader) GetPreflight(ctx context.Context) (domain.PreflightResult, error) {
	if r == nil || r.client == nil {
		return domain.PreflightResult{Status: "Warning", Checks: []domain.PreflightCheck{{Name: "kubernetes", Status: "Unknown", Message: "Kubernetes client is not configured"}}}, nil
	}
	checks := []domain.PreflightCheck{}
	checks = append(checks, r.objectCheck(ctx, schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}, "", r.namespace, "namespace"))
	checks = append(checks, r.objectCheck(ctx, schema.GroupVersionResource{Group: "storage.k8s.io", Version: "v1", Resource: "storageclasses"}, "", r.storageClassName, "storageClass"))
	if hosts, err := r.hosts(ctx); err != nil {
		checks = append(checks, unmet(ctx, "hosts", "Failed", err))
	} else {
		checks = append(checks, hostCheck(hosts))
	}
	vms, err := r.client.Resource(schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}).Namespace(r.namespace).List(ctx, v1.ListOptions{})
	if err != nil {
		checks = append(checks, unmet(ctx, "virtualMachines", "Warning", err))
	} else {
		checks = append(checks, domain.PreflightCheck{Name: "virtualMachines", Status: "OK", Message: "Current VM resources: " + strconv.Itoa(len(vms.Items))})
	}
	_, err = r.client.Resource(schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "vpcs"}).List(ctx, v1.ListOptions{Limit: 1})
	if err != nil {
		checks = append(checks, unmet(ctx, "kube-ovn-vpc", "Failed", err))
	} else {
		checks = append(checks, domain.PreflightCheck{Name: "kube-ovn-vpc", Status: "OK", Message: "kube-ovn VPC CRD is available"})
	}
	_, err = r.client.Resource(schema.GroupVersionResource{Group: "k8s.cni.cncf.io", Version: "v1", Resource: "network-attachment-definitions"}).Namespace(r.namespace).List(ctx, v1.ListOptions{Limit: 1})
	if err != nil {
		checks = append(checks, unmet(ctx, "multus", "Failed", err))
	} else {
		checks = append(checks, domain.PreflightCheck{Name: "multus", Status: "OK", Message: "Multus NetworkAttachmentDefinition CRD is available"})
	}
	_, err = r.client.Resource(schema.GroupVersionResource{Group: "kubeovn.io", Version: "v1", Resource: "vpc-nat-gateways"}).List(ctx, v1.ListOptions{Limit: 1})
	if err != nil {
		checks = append(checks, unmet(ctx, "kube-ovn-nat-gateway", "Warning", fmt.Errorf("public subnet egress unavailable: %w", err)))
	} else {
		checks = append(checks, domain.PreflightCheck{Name: "kube-ovn-nat-gateway", Status: "OK", Message: "kube-ovn VPC NAT gateway CRD is available"})
	}
	if r.backups != "" {
		checks = append(checks, r.backupCheck(ctx))
	}
	if readonly.On() {
		checks = append(checks, domain.PreflightCheck{Name: "readOnly", Status: "Warning", Message: "FJORD_READ_ONLY is on: nothing can be changed"})
	}
	status := "OK"
	for _, worse := range []string{"Warning", "Unknown", "Failed"} {
		if slices.ContainsFunc(checks, func(check domain.PreflightCheck) bool { return check.Status == worse }) {
			status = worse
		}
	}
	return domain.PreflightResult{Status: status, Checks: checks}, nil
}

// hostCheck fails when no VM can start anywhere, and warns of hosts that do not work.
func hostCheck(hosts []domain.Host) domain.PreflightCheck {
	check := domain.PreflightCheck{Name: "hosts", Status: "OK"}
	run := 0
	var down []string
	for _, host := range hosts {
		if host.RunsVMs() {
			run++
		}
		if host.Status != domain.HostReady {
			down = append(down, host.Name)
		}
	}
	check.Message = fmt.Sprintf("Hosts that can run VMs: %d of %d", run, len(hosts))
	if len(down) > 0 {
		check.Status = "Warning"
		check.Message += "; not ready: " + strings.Join(down, ", ")
	}
	if run == 0 {
		check.Status = "Failed"
	}
	return check
}

// unmet is a check that ended with err. When the time for all checks is up it says nothing about the cluster.
func unmet(ctx context.Context, name, status string, err error) domain.PreflightCheck {
	if ctx.Err() != nil {
		return domain.PreflightCheck{Name: name, Status: "Unknown", Message: "the cluster did not answer in time"}
	}
	return domain.PreflightCheck{Name: name, Status: status, Message: err.Error()}
}

// backupLate is when the last database backup counts as too old: one every six hours, two of which failed.
const backupLate = 13 * time.Hour

func (r *StatusReader) backupCheck(ctx context.Context) domain.PreflightCheck {
	check := domain.PreflightCheck{Name: "databaseBackup", Status: "Warning"}
	namespace, name, _ := strings.Cut(r.backups, "/")
	job, err := r.client.Resource(schema.GroupVersionResource{Group: "batch", Version: "v1", Resource: "cronjobs"}).Namespace(namespace).Get(ctx, name, v1.GetOptions{})
	if err != nil {
		return unmet(ctx, check.Name, check.Status, err)
	}
	last, err := time.Parse(time.RFC3339, statusField(job, "lastSuccessfulTime"))
	if err != nil {
		check.Message = "No scheduled database backup has succeeded yet"
		return check
	}
	check.Message = "Last scheduled database backup: " + last.UTC().Format("2006-01-02 15:04 UTC")
	if time.Since(last) < backupLate {
		check.Status = "OK"
	}
	return check
}

func (r *StatusReader) objectCheck(ctx context.Context, gvr schema.GroupVersionResource, namespace string, name string, label string) domain.PreflightCheck {
	var err error
	if namespace == "" {
		_, err = r.client.Resource(gvr).Get(ctx, name, v1.GetOptions{})
	} else {
		_, err = r.client.Resource(gvr).Namespace(namespace).Get(ctx, name, v1.GetOptions{})
	}
	if err != nil {
		return unmet(ctx, label, "Failed", err)
	}
	return domain.PreflightCheck{Name: label, Status: "OK", Message: name}
}

func (r *StatusReader) listEvents(ctx context.Context, vmID string) ([]*unstructured.Unstructured, error) {
	list, err := r.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "events"}).
		Namespace(r.namespace).
		List(ctx, v1.ListOptions{FieldSelector: "involvedObject.name=" + vmID})
	if err != nil {
		return nil, err
	}
	events := make([]*unstructured.Unstructured, 0, len(list.Items))
	start := 0
	if len(list.Items) > 8 {
		start = len(list.Items) - 8
	}
	for i := start; i < len(list.Items); i++ {
		event := list.Items[i]
		events = append(events, &event)
	}
	return events, nil
}

// listImportEvents returns the warning events of a root disk import: those on the DataVolume, and those on the
// "prime" PVC that CDI imports into before handing the data to the target PVC (named prime-<target PVC UID>).
// Events outlive their objects (about an hour), and a DataVolume can be re-created under the same name, so
// events on the DataVolume count only when they belong to the current one (its UID).
func (r *StatusReader) listImportEvents(ctx context.Context, dataVolumeName string, dv, pvc *unstructured.Unstructured) ([]*unstructured.Unstructured, error) {
	names := []string{dataVolumeName}
	if pvc != nil && pvc.GetUID() != "" {
		names = append(names, "prime-"+string(pvc.GetUID()))
	}
	var events []*unstructured.Unstructured
	for _, name := range names {
		list, err := r.client.Resource(schema.GroupVersionResource{Version: "v1", Resource: "events"}).
			Namespace(r.namespace).
			List(ctx, v1.ListOptions{FieldSelector: "type=Warning,involvedObject.name=" + name})
		if err != nil {
			return nil, err
		}
		for i := range list.Items {
			event := &list.Items[i]
			if name == dataVolumeName {
				uid, _, _ := unstructured.NestedString(event.Object, "involvedObject", "uid")
				if dv == nil || uid != string(dv.GetUID()) {
					continue // an earlier DataVolume of the same name
				}
			}
			events = append(events, event)
		}
	}
	return events, nil
}

// importFailure returns the error of a root disk import that is not going to succeed on its own, or "".
// CDI retries a failed import forever, so the DataVolume stays in progress. A DataVolume "Error" event (for
// example "DataVolume too small to contain image") is final; an import error is treated as final once it
// has repeated, so a single dropped download does not fail the VM.
func importFailure(events []*unstructured.Unstructured) string {
	const repeatedImportErrors = 3
	var message, latest string
	for _, event := range events {
		kind, _, _ := unstructured.NestedString(event.Object, "involvedObject", "kind")
		reason := stringField(event, "reason")
		count, _, _ := unstructured.NestedInt64(event.Object, "count")
		// CDI also reports a failure to read a pod's progress as "Error"; the import itself goes on.
		if strings.Contains(stringField(event, "message"), `/metrics"`) {
			continue
		}
		final := (kind == "DataVolume" && reason == "Error") || (reason == "ErrImportFailed" && count >= repeatedImportErrors)
		if !final {
			continue
		}
		if timestamp := stringField(event, "lastTimestamp"); message == "" || timestamp >= latest {
			message, latest = stringField(event, "message"), timestamp
		}
	}
	return message
}

func runtimeStatus(vm *unstructured.Unstructured, vmi *unstructured.Unstructured, dv *unstructured.Unstructured) string {
	if vm == nil && vmi == nil && dv == nil {
		return "Missing"
	}
	dvPhase := statusField(dv, "phase")
	if dvPhase == "" {
		dvPhase = statusField(dv, "printableStatus")
	}
	if dvPhase != "" && dvPhase != "Succeeded" {
		return "Importing"
	}
	vmStatus := statusField(vm, "printableStatus")
	vmiPhase := statusField(vmi, "phase")
	// A DataVolume CDI has not started yet has no volume, and KubeVirt says ErrorPvcNotFound until it has
	// (kubevirt v1.9.1 pkg/virt-controller/watch/vmi/datavolumes.go:130). The disk is still coming.
	if vmStatus == "ErrorPvcNotFound" && dv != nil && dvPhase == "" {
		return "Importing"
	}
	// KubeVirt says this of a VM that is turned off as well.
	if strategy, _, _ := unstructured.NestedString(objectOf(vm), "spec", "runStrategy"); vmStatus == "DataVolumeError" && strategy == "Halted" && vmi == nil {
		return "Stopped"
	}
	if strings.Contains(strings.ToLower(vmStatus), "error") || strings.Contains(strings.ToLower(vmStatus), "failed") {
		return "Failed"
	}
	if notStarting(vm) != "" {
		return "Failed"
	}
	// It cannot tell, typically as the VM's host does not answer (kubevirt v1.9.1
	// staging/src/kubevirt.io/api/core/v1/types.go:2075).
	if vmStatus == "Unknown" {
		return domain.StatusUnknown
	}
	// KubeVirt's own order puts Stopping before Paused and Paused before Running
	// (kubevirt v1.9.1 pkg/virt-controller/watch/vm/vm.go setPrintableStatus).
	if vmStatus == "Stopping" || vmStatus == "Paused" {
		return vmStatus
	}
	if vmiPhase == "Running" || vmStatus == "Running" {
		return "Running"
	}
	if vmStatus == "Stopped" {
		// KubeVirt says Stopped once the VMI has ended, while it is still there (kubevirt v1.9.1
		// pkg/virt-controller/watch/vm/vm.go:2605-2610). A VM turned off by its user loses its VMI soon after: until
		// then it is stopping, and a backup or a snapshot refuses it. Under another strategy an ended VMI may stay.
		// So is one whose stop KubeVirt has not acted on yet (haltActedOn): it may still make a VMI.
		if strategy, _, _ := unstructured.NestedString(objectOf(vm), "spec", "runStrategy"); strategy == "Halted" &&
			(vmi != nil || vm != nil && !haltActedOn(vm)) {
			return "Stopping"
		}
		return "Stopped"
	}
	return "Provisioning"
}

// Why a VM does not start, for what KubeVirt goes on trying again.
const (
	startKeepsFailing = "CrashLoopBackOff"
	imageNotPulled    = "ImagePullBackOff"
)

// notStarting says why a VM that KubeVirt starts again and again does not come up, or nothing. Between two tries it says
// CrashLoopBackOff and during one Starting, as of any VM, but keeps the count of the failures until the VM runs
// (kubevirt v1.9.1 pkg/virt-controller/watch/vm/vm.go syncStartFailureStatus).
func notStarting(vm *unstructured.Unstructured) string {
	switch statusField(vm, "printableStatus") {
	case "CrashLoopBackOff":
		return startKeepsFailing
	case "ErrImagePull", "ImagePullBackOff":
		return imageNotPulled
	case "Starting":
		if failures, _, _ := unstructured.NestedInt64(vm.Object, "status", "startFailure", "consecutiveFailCount"); failures > 0 {
			return startKeepsFailing
		}
	}
	return ""
}

// objectOf is an object's content, nil for none.
func objectOf(obj *unstructured.Unstructured) map[string]any {
	if obj == nil {
		return nil
	}
	return obj.Object
}

func statusField(obj *unstructured.Unstructured, field string) string {
	if obj == nil {
		return ""
	}
	value, _, _ := unstructured.NestedString(obj.Object, "status", field)
	return value
}

func runtimeDetail(vm domain.VirtualMachine, kubeVM *unstructured.Unstructured, vmi *unstructured.Unstructured, dv *unstructured.Unstructured, pvc *unstructured.Unstructured, events []*unstructured.Unstructured, importEvents []*unstructured.Unstructured) domain.VirtualMachineDetail {
	runtime := runtimeStatus(kubeVM, vmi, dv)
	reason, message := failureFromConditions(kubeVM, vmi, dv, pvc)
	if runtime == "Importing" {
		if failure := importFailure(importEvents); failure != "" {
			runtime, reason, message = "Failed", "ImportFailed", failure
		}
	}
	// The console has words for these. What the cluster says of an image names its registry.
	if why := notStarting(kubeVM); why != "" && runtime == "Failed" && reason != "FailedBackendStorageCreate" {
		reason, message = why, ""
	}
	detail := domain.VirtualMachineDetail{
		VirtualMachine:   vm,
		RuntimeStatus:    runtime,
		FailureReason:    reason,
		FailureMessage:   message,
		VMIPhase:         statusField(vmi, "phase"),
		NodeName:         statusField(vmi, "nodeName"),
		DataVolumePhase:  statusField(dv, "phase"),
		DataVolumeStatus: statusField(dv, "progress"),
		PVCPhase:         statusField(pvc, "phase"),
		PVCCapacity:      pvcCapacity(pvc),
		ConsoleAvailable: consoleOpen(runtime, statusField(vmi, "phase")),
		Events:           runtimeEvents(events),
	}
	if pvc != nil {
		detail.RootDiskGrowing, detail.RootDiskGrowMessage = claimGrowth(claimBytes(vm.RootDiskBytes, 0), pvc.Object)
	}
	detail.Restarting = kubeVM != nil && restartUnderWay(kubeVM)
	if vmi == nil {
		return detail
	}
	if runtime == "Paused" {
		detail.PauseReason = pauseReason(vmi)
	}
	detail.VMIIP = instanceIP(vmi)
	return detail
}

func failureFromConditions(objects ...*unstructured.Unstructured) (string, string) {
	for _, obj := range objects {
		if obj == nil {
			continue
		}
		conditions, ok, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
		if !ok {
			continue
		}
		for _, item := range conditions {
			condition, ok := item.(map[string]any)
			if !ok {
				continue
			}
			status, _ := condition["status"].(string)
			reason, _ := condition["reason"].(string)
			message, _ := condition["message"].(string)
			if status == "False" && isFailureSignal(reason, message) {
				return reason, message
			}
		}
	}
	return "", ""
}

func isFailureSignal(reason string, message string) bool {
	text := strings.ToLower(reason + " " + message)
	for _, signal := range []string{"fail", "error", "unschedulable", "insufficient", "exceeded", "forbidden", "invalid", "timeout"} {
		if strings.Contains(text, signal) {
			return true
		}
	}
	return false
}

func pvcCapacity(pvc *unstructured.Unstructured) string {
	if pvc == nil {
		return ""
	}
	capacity, _, _ := unstructured.NestedStringMap(pvc.Object, "status", "capacity")
	return capacity["storage"]
}

func runtimeEvents(events []*unstructured.Unstructured) []domain.RuntimeEvent {
	result := make([]domain.RuntimeEvent, 0, len(events))
	for _, event := range events {
		if event == nil {
			continue
		}
		result = append(result, domain.RuntimeEvent{
			Type:    stringField(event, "type"),
			Reason:  stringField(event, "reason"),
			Message: stringField(event, "message"),
		})
	}
	return result
}

func stringField(obj *unstructured.Unstructured, field string) string {
	value, _, _ := unstructured.NestedString(obj.Object, field)
	return value
}

// VirtualMachineLeft tells what the cluster still holds of a deleted VM, as "kind name": the VirtualMachine, its
// instance, and its disks, as DataVolumes or claims. Nothing means it has let the VM go. Until then the VM may still be running, and can be forced
// off, and its disks still take their room, which its project's quota counts until the row goes.
func (r *StatusReader) VirtualMachineLeft(ctx context.Context, vm domain.VirtualMachine) ([]string, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}
	type object struct {
		kind     string
		resource schema.GroupVersionResource
		name     string
	}
	objects := []object{
		{"VirtualMachine", schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachines"}, vm.ID},
		{"VirtualMachineInstance", schema.GroupVersionResource{Group: "kubevirt.io", Version: "v1", Resource: "virtualmachineinstances"}, vm.ID},
	}
	for _, name := range vmDiskNames(vm) {
		objects = append(objects,
			object{"DataVolume", schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}, name},
			object{"PersistentVolumeClaim", schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}, name})
	}
	var left []string
	for _, o := range objects {
		_, err := r.get(ctx, o.resource, o.name)
		if err == nil {
			left = append(left, o.kind+" "+o.name)
		} else if !apierrors.IsNotFound(err) {
			return nil, err
		}
	}
	// The drive's copies, but a disk of their name not marked as the VM's: the delete leaves it, so it is not waited for.
	dvResource := schema.GroupVersionResource{Group: "cdi.kubevirt.io", Version: "v1beta1", Resource: "datavolumes"}
	claimResource := schema.GroupVersionResource{Version: "v1", Resource: "persistentvolumeclaims"}
	for _, generation := range vmMediaGenerations(vm) {
		name := MediaName(vm.ID, generation)
		var found [2]map[string]any
		for i, resource := range []schema.GroupVersionResource{dvResource, claimResource} {
			obj, err := r.get(ctx, resource, name)
			if err == nil {
				found[i] = obj.Object
			} else if !apierrors.IsNotFound(err) {
				return nil, err
			}
		}
		dvOurs, claimOurs, _ := mediaCopyToDelete(found[0], found[1], vm, generation)
		if dvOurs {
			left = append(left, "DataVolume "+name)
		}
		if claimOurs {
			left = append(left, "PersistentVolumeClaim "+name)
		}
	}
	return left, nil
}
