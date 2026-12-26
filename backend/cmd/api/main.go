package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/config"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/httpapi"
	"github.com/vldskj/fjord-cloud/backend/internal/imageprobe"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/store"
)

func main() {
	cfg := config.Load()
	held, err := cfg.Cleanup()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	db, err := store.NewPostgres(cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("database setup failed: %v", err)
	}
	defer db.Close()
	// Before anything changes, the schema too: when a pod is deleted, its replacement starts while it still
	// finishes what it was doing, and the locks that keep changes apart are each process's own. Until then nothing
	// listens, so the pod is not ready.
	lead, err := db.Lead(context.Background(), leadCheckInterval)
	if err != nil {
		log.Fatalf("take the lead: %v", err)
	}
	go func() {
		<-lead.Lost()
		// Another API may lead now; going on would change things beside it.
		log.Fatalf("stopping: lost the database lock that lets this api change things")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := db.ApplySchema(ctx); err != nil {
		log.Fatalf("database schema setup failed: %v", err)
	}
	if err := httpapi.EnsureFirstAdmin(ctx, db, cfg.BootstrapAdminPassword, cfg.BootstrapAdminKeepPassword); err != nil {
		log.Fatalf("first admin: %v", err)
	}

	reservedCIDRs, err := cfg.ReservedPrefixes()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	imageAllowedCIDRs, err := cfg.ImageAllowedPrefixes()
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	prober := imageprobe.New(reservedCIDRs, imageAllowedCIDRs)
	go backfillImageSizes(db, prober)
	handler := httpapi.NewRouterWithDependencies(httpapi.Dependencies{Version: cfg.Version, Store: db, ReservedCIDRs: reservedCIDRs, ImageProber: prober})
	accountOptions := httpapi.AccountOptions{SecureCookie: cfg.CookieSecure, Audit: db}
	if cfg.KubeVirtEnabled {
		applier, err := kubevirt.NewDynamicApplier(cfg.KubeconfigPath)
		if err != nil {
			log.Fatalf("kubevirt applier setup failed: %v", err)
		}
		statusReader, err := kubevirt.NewDynamicStatusReader(cfg.KubeVirtNamespace, cfg.KubeVirtStorageClassName, cfg.KubeconfigPath)
		if err != nil {
			log.Fatalf("kubevirt status reader setup failed: %v", err)
		}
		consoleStreamer, err := kubevirt.NewConsoleStreamer(cfg.KubeVirtNamespace, cfg.KubeconfigPath)
		if err != nil {
			log.Fatalf("kubevirt console streamer setup failed: %v", err)
		}
		bootLogReader, err := kubevirt.NewKubernetesBootLogReader(cfg.KubeVirtNamespace, cfg.KubeconfigPath)
		if err != nil {
			log.Fatalf("kubevirt boot log reader setup failed: %v", err)
		}
		uploader, err := kubevirt.NewDynamicUploader(cfg.KubeVirtNamespace, cfg.KubeconfigPath, cfg.CDIUploadProxyURL)
		if err != nil {
			log.Fatalf("image uploader setup failed: %v", err)
		}
		uploadMaxBytes, err := cfg.ImageUploadMaxBytes()
		if err != nil {
			log.Fatalf("config: %v", err)
		}
		uploads := httpapi.NewUploadTable()
		imageCache := kubevirt.NewImageCache(cfg.KubeVirtNamespace, cfg.KubeVirtStorageClassName, cfg.KubeVirtDiskAccessMode, applier, statusReader, db,
			httpapi.NewImageSnapshotSource(db, statusReader)).WithUploads(uploads, time.Now()).WithCleanup(held)
		statusReader.UseCleanup(held)
		statusReader.UseBackups(cfg.BackupCronJob)
		// unseen has what could not be looked at for the list of what cleanup would delete.
		var unseen []error
		if held.IsOff() {
			log.Printf("cleanup is off: what would be deleted from the cluster is only logged")
			for range 2 { // the first round may only find out where an image stands
				unseen = append(unseen, reportHeld(imageCache.ReconcileOnce))
			}
			unseen = append(unseen, reportHeld(func(ctx context.Context) error { return readDisks(ctx, db, statusReader) }))
		}
		go imageCache.Run(context.Background(), 15*time.Second)
		provisioner := kubevirt.NewProvisioner(cfg.KubeVirtNamespace, cfg.KubeVirtStorageClassName, applier)
		vmDNSServers, err := cfg.VMDNSServerList()
		if err != nil {
			log.Fatalf("config: %v", err)
		}
		provisioner.SetSubnetDNSServers(vmDNSServers)
		diskAccessMode, err := cfg.DiskAccessMode()
		if err != nil {
			log.Fatalf("config: %v", err)
		}
		provisioner.SetDiskAccessMode(diskAccessMode)
		provisioner.SetSnapshotClass(cfg.SnapshotClass)
		deps := httpapi.Dependencies{
			Version:             cfg.Version,
			Store:               db,
			Provisioner:         provisioner,
			StatusReader:        statusReader,
			ConsoleStreamer:     consoleStreamer,
			ReservedCIDRs:       reservedCIDRs,
			ImageProber:         prober,
			Registries:          prober,
			BootLogReader:       bootLogReader,
			ImageCache:          imageCache,
			ImageUploader:       uploader,
			ImageUploads:        uploads,
			ImageUploadMaxBytes: uploadMaxBytes,
			// The status reader also works out volumes' status.
			VolumeStateReader: statusReader,
			// And snapshots'; /api/v1/health reports whether the cluster serves them.
			SnapshotStateReader: statusReader,
			Cleanup:             held,
		}
		accountOptions.ProjectLeftovers = func(ctx context.Context, projectID string) ([]string, error) {
			return statusReader.ProjectLeftovers(ctx, cfg.KubernetesNamespace, projectID)
		}
		if cfg.NetworkProvisioningEnabled {
			if err := cfg.CheckEgressMode(); err != nil {
				log.Fatalf("config: %v", err)
			}
			networkProvisioner := kubevirt.NewNetworkProvisioner(cfg.KubeVirtNamespace, cfg.OVNExternalNetwork, applier)
			networkProvisioner.UseCleanup(held)
			deps.NetworkProvisioner = networkProvisioner
			deps.NetworkStatusReader = statusReader
			// Before anything writes a subnet's reserved addresses, which would otherwise lose those of load
			// balancers, DNS servers and containers.
			networkProvisioner.UseLoadBalancers(cfg.LoadBalancerImage, db.ListSubnetReservedIPs)
			dnsImage, dnsAddress, err := cfg.VPCDNS()
			if err != nil {
				log.Fatalf("config: %v", err)
			}
			// Before anything writes a VPC's routes, which would otherwise lose the DNS server's.
			networkProvisioner.UseVPCDNS(dnsImage, cfg.EgressGatewayImage, dnsAddress, vmDNSServers)
			networkProvisioner.UseVPCDNSLookup(db.VPCDNSAddress)
			provisioner.SetVPCDNSAddress(dnsAddress)
			deps.VPCDNS = dnsImage != ""
			log.Printf("vpc dns: image=%q address=%s", dnsImage, dnsAddress)
			// Before serving, so VPCs from before security groups have their default group in the cluster when a
			// VM is attached to it. A failure leaves the groups as they were; the API is still useful.
			syncCtx, cancelSync := context.WithTimeout(context.Background(), time.Minute)
			if err := networkProvisioner.SyncSecurityGroups(syncCtx, securityGroupsToSync(db.ListAllSecurityGroups, db.ListAllLoadBalancers)); err != nil {
				log.Printf("sync security groups: %v", err)
				unseen = append(unseen, err)
			}
			cancelSync()
			blocked, err := cfg.EgressBlockedList()
			if err != nil {
				log.Fatalf("config: %v", err)
			}
			if cfg.EgressMode == kubevirt.EgressNode {
				// The DNS servers VPC VMs are given stay reachable even inside a blocked range.
				networkProvisioner.UseNodeEgress(cfg.EgressGatewayImage, blocked, vmDNSServers)
				// No external network to look up: public subnets are always available.
				log.Printf("network provisioning enabled: node egress through %s, blocking %v except DNS to %v", cfg.EgressGatewayImage, blocked, vmDNSServers)
			} else {
				deps.OVNExternalNetwork = cfg.OVNExternalNetwork
				log.Printf("network provisioning enabled: externalNetwork=%s", cfg.OVNExternalNetwork)
			}
			deps.FloatingIPRanges, err = cfg.FloatingIPRanges()
			if err != nil {
				log.Fatalf("config: %v", err)
			}
			deps.FloatingIPNetwork = cfg.OVNExternalNetwork
			networkProvisioner.UseSubnetGuard(blocked, vmDNSServers, deps.FloatingIPRanges, db.ListSubnetsInside)
			networkProvisioner.UseFloatingIPs(db.ListNetworkFloatingIPs)
			deps.FloatingIPNetworks = db.ListFloatingIPNetworks
			// After the egress mode is set, which decides the gateway. Without a range there may still be
			// attached addresses from before it was removed.
			syncCtx, cancelSync = context.WithTimeout(context.Background(), time.Minute)
			if err := networkProvisioner.SyncFloatingIPs(syncCtx, db.ListFloatingIPNetworks); err != nil {
				log.Printf("sync floating ips: %v", err)
				unseen = append(unseen, err)
			}
			cancelSync()
			// Containers need a VPC: the default pod network leads to the cluster.
			containers, err := kubevirt.NewContainerCluster(kubevirt.ContainerConfig{
				Namespace: cfg.ContainerNamespace, NetworkNamespace: cfg.KubeVirtNamespace, RuntimeClass: cfg.ContainerRuntimeClass,
				DNSServers: vmDNSServers, VPCDNSAddress: dnsAddress,
			}, cfg.KubeconfigPath)
			if err != nil {
				log.Fatalf("container setup failed: %v", err)
			}
			deps.Containers = containers
			// Links to control planes use the images of load balancers and DNS servers, which are set above.
			versions, maxClusters, err := cfg.Kubernetes()
			if err != nil {
				log.Fatalf("config: %v", err)
			}
			controlPlanes, err := kubevirt.NewControlPlanes(cfg.KubernetesNamespace, cfg.KubeconfigPath)
			if err != nil {
				log.Fatalf("kubernetes setup failed: %v", err)
			}
			deps.Kubernetes = &httpapi.Kubernetes{Store: db, ControlPlanes: controlPlanes, Tenants: controlPlanes, Links: networkProvisioner,
				Workers: kubevirt.NewKubernetesWorkers(provisioner, statusReader, cfg.KubernetesWorkerImage), Versions: versions, MaxClusters: maxClusters}
			log.Printf("kubernetes clusters: versions=%v", versions)
			go deleteLeftoverFloatingIPs(networkProvisioner, db, time.Minute)
			log.Printf("floating ips: range=%q", cfg.FloatingIPRange)
		} else {
			deps.VPCNetworkingUnavailable = true
			log.Printf("network provisioning disabled: VPCs and subnets cannot be created, and VMs use the default pod network")
		}
		var loadBalancers *httpapi.LoadBalancerSync
		var dns *httpapi.VPCDNSSync
		var containers *httpapi.ContainerSync
		var kubernetes *httpapi.KubernetesSync
		var vmDeletes *httpapi.VMDeleteSync
		var guards *httpapi.SubnetGuardSync
		var fipSync *httpapi.FloatingIPSync
		handler, loadBalancers, dns, containers, kubernetes, vmDeletes, guards, fipSync = httpapi.NewRouterWithSyncs(deps)
		if cfg.NetworkProvisioningEnabled {
			go containers.Run(context.Background(), 10*time.Second)
			// It changes the workers of users' clusters to what the database says, so with cleanup off it waits.
			if !held.IsOff() {
				go kubernetes.Run(context.Background(), 5*time.Second)
			}
			go loadBalancers.Run(context.Background(), 15*time.Second)
			go dns.Run(context.Background(), 5*time.Second)
			go guards.Run(context.Background(), time.Minute)
		}
		if held.IsOff() {
			unseen = append(unseen, reportHeld(containers.Held))
			clusters, err := db.ListAllKubernetesClusters(context.Background())
			if len(clusters) > 0 {
				log.Printf("cleanup is off: %d kubernetes clusters are left as they are; what would change in them is not in this list", len(clusters))
			}
			unseen = append(unseen, err)
			deleting, err := db.ListDeletingVirtualMachines(context.Background())
			if err := errors.Join(append(unseen, err)...); err != nil {
				log.Printf("cleanup is off: NOT everything could be looked at, so the list is not complete: %v", err)
			} else {
				log.Printf("cleanup is off: looked at everything; %d things would be deleted", held.Held()+len(deleting))
			}
		}
		go vmDeletes.Run(context.Background(), 5*time.Second)
		go fipSync.Run(context.Background(), time.Minute)
		log.Printf("kubevirt provisioning enabled: namespace=%s storageClass=%s", cfg.KubeVirtNamespace, cfg.KubeVirtStorageClassName)
	}

	go func() {
		for ; ; time.Sleep(24 * time.Hour) {
			if err := db.DeleteOldAudit(context.Background(), time.Now().AddDate(-1, 0, 0)); err != nil {
				log.Printf("delete old audit log: %v", err)
			}
		}
	}()

	server := &http.Server{
		Addr:    cfg.Addr,
		Handler: httpapi.WithAccounts(handler, db, accountOptions),
	}

	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		log.Fatalf("listen on %s: %v", cfg.Addr, err)
	}
	stopping, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	log.Printf("fjord api listening on %s", cfg.Addr)
	if err := serve(stopping, server, listener, drainTimeout); err != nil {
		log.Fatalf("api server failed: %v", err)
	}
}

// leadCheckInterval is how often a waiting API asks for the lead, and how often the leader checks it still has it.
const leadCheckInterval = 2 * time.Second

// drainTimeout is how long changes under way get to finish when the pod is told to stop. The pod's
// terminationGracePeriodSeconds in deploy/dev/fjord.yaml leaves room for it.
const drainTimeout = 75 * time.Second

// serve answers on listener until ctx ends, then stops taking requests and lets the changes under way finish, for
// at most drain: a change cut off by a restart would leave its record and the cluster apart. Reads end at once, as a
// followed container log or a console would otherwise hold the restart up for the whole drain.
func serve(ctx context.Context, server *http.Server, listener net.Listener, drain time.Duration) error {
	reads, endReads := context.WithCancel(context.Background())
	defer endReads()
	var work underWay
	handler := server.Handler
	server.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			handler.ServeHTTP(w, r)
			return
		}
		if !work.enter() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"API_STOPPING","message":"the api is restarting; try again"}}`+"\n")
			return
		}
		defer work.leave()
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			readCtx, cancel := context.WithCancel(r.Context())
			defer cancel()
			stop := context.AfterFunc(reads, cancel)
			defer stop()
			r = r.WithContext(readCtx)
		}
		handler.ServeHTTP(w, r)
	})
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	select {
	case err := <-served:
		return err
	case <-ctx.Done():
	}
	log.Printf("stopping: ending reads, letting changes under way finish")
	endReads()
	draining, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	// The listener stays open meanwhile, so the health check passes. A Service cuts the connections of a pod
	// that is not ready, the ones of the changes under way among them.
	select {
	case <-work.stop():
	case <-draining.Done():
	}
	if err := server.Shutdown(draining); err != nil {
		return fmt.Errorf("finish requests under way: %w", err)
	}
	if err := <-served; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// underWay counts the requests being served, and turns new ones away once the API is stopping.
type underWay struct {
	mu       sync.Mutex
	n        int
	stopping bool
	idle     chan struct{}
}

func (u *underWay) enter() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.stopping {
		return false
	}
	u.n++
	return true
}

func (u *underWay) leave() {
	u.mu.Lock()
	defer u.mu.Unlock()
	u.n--
	if u.stopping && u.n == 0 {
		close(u.idle)
	}
}

// stop turns new requests away and gives a channel closed when none is left.
func (u *underWay) stop() <-chan struct{} {
	u.mu.Lock()
	defer u.mu.Unlock()
	if !u.stopping {
		u.stopping, u.idle = true, make(chan struct{})
		if u.n == 0 {
			close(u.idle)
		}
	}
	return u.idle
}

// securityGroupsToSync lists the users' groups and the load balancers' own. The sync deletes every group it is
// not given, so an error in either list is one for both.
func securityGroupsToSync(
	groups func(context.Context) ([]domain.SecurityGroupDetail, error),
	loadBalancers func(context.Context) ([]domain.LoadBalancer, error),
) func(context.Context) ([]domain.SecurityGroupDetail, error) {
	return func(ctx context.Context) ([]domain.SecurityGroupDetail, error) {
		all, err := groups(ctx)
		if err != nil {
			return nil, err
		}
		lbs, err := loadBalancers(ctx)
		if err != nil {
			return nil, err
		}
		for _, lb := range lbs {
			all = append(all, lb.SecurityGroup())
		}
		return all, nil
	}
}

// reportHeld looks for what cleanup would delete, which logs it.
func reportHeld(look func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return look(ctx)
}

// readDisks reads the disks of all volumes and VMs, which otherwise happens only when somebody looks at them.
func readDisks(ctx context.Context, db *store.Postgres, reader *kubevirt.StatusReader) error {
	projects, err := db.ListProjects(ctx)
	if err != nil {
		return fmt.Errorf("read disks: %w", err)
	}
	var errs []error
	for _, project := range projects {
		volumes, err := db.ListVolumes(ctx, project.ID)
		if err == nil {
			_, err = reader.VolumeStates(ctx, volumes)
		}
		vms, vmErr := db.ListVirtualMachines(ctx, project.ID)
		if vmErr == nil {
			_, vmErr = reader.RootDiskStates(ctx, vms)
		}
		if err := errors.Join(err, vmErr); err != nil {
			errs = append(errs, fmt.Errorf("read disks of project %s: %w", project.ID, err))
		}
	}
	return errors.Join(errs...)
}

// deleteLeftoverFloatingIPs keeps removing floating IPs from the cluster that the database does not have.
func deleteLeftoverFloatingIPs(provisioner *kubevirt.NetworkProvisioner, db *store.Postgres, every time.Duration) {
	for range time.Tick(every) {
		ctx, cancel := context.WithTimeout(context.Background(), every)
		if err := provisioner.DeleteLeftoverFloatingIPs(ctx, db.ListFloatingIPNetworks); err != nil {
			log.Printf("delete leftover floating ips: %v", err)
		}
		cancel()
	}
}

type imageSizes interface {
	ListImagesWithoutVirtualSize(ctx context.Context) ([]domain.Image, error)
	SetImageVirtualSize(ctx context.Context, imageID string, virtualSizeBytes int64) error
	SetImageCacheState(ctx context.Context, imageID, from string, state domain.ImageCacheState) (bool, error)
}

// backfillImageSizes probes images registered before sizes were recorded, so VM creation can check them.
// One in a format that is not taken any more fails, so that no more VMs are made from it.
func backfillImageSizes(db imageSizes, prober httpapi.ImageProber) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	images, err := db.ListImagesWithoutVirtualSize(ctx)
	if err != nil {
		log.Printf("image size backfill: list images: %v", err)
		return
	}
	for _, image := range images {
		size, err := prober.VirtualSize(ctx, image.SourceURL)
		if err != nil {
			log.Printf("image size backfill: %s: %v", image.ID, err)
			if errors.Is(err, imageprobe.ErrUploadFormat) || errors.Is(err, imageprobe.ErrOtherFiles) {
				state := domain.ImageCacheState{CacheVolume: image.CacheVolume, CacheStatus: domain.ImageCacheFailed, Status: "Failed", StatusMessage: "쓸 수 없는 형식입니다. qcow2, raw, iso 파일 하나로 다시 등록하세요"}
				if _, err := db.SetImageCacheState(ctx, image.ID, image.CacheStatus, state); err != nil {
					log.Printf("image size backfill: %s: save: %v", image.ID, err)
				}
			}
			continue
		}
		if err := db.SetImageVirtualSize(ctx, image.ID, size); err != nil {
			log.Printf("image size backfill: %s: save: %v", image.ID, err)
			continue
		}
		log.Printf("image size backfill: %s is %d bytes", image.ID, size)
	}
}
