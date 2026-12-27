package main

import (
	"context"
	"crypto/md5"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
)

// The test binary is the API too, so that the test runs it as it is deployed.
func TestMain(m *testing.M) {
	if os.Getenv("FJORD_TEST_RUN_API") != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

// fakeCluster is a Kubernetes API without controllers: it keeps what it is given and counts the writes.
type fakeCluster struct {
	mu      sync.Mutex
	objects map[string]map[string]any // by path
	writes  []string
}

var listKinds = map[string]string{"pods": "PodList", "secrets": "SecretList", "events": "EventList", "configmaps": "ConfigMapList", "deployments": "DeploymentList"}

func (c *fakeCluster) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	reply := func(code int, body any) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(body)
	}
	path := r.URL.Path
	wrote := func(verb, path string) { c.writes = append(c.writes, verb+" "+path[strings.LastIndex(path, "/")+1:]) }
	change := func(object, wanted map[string]any) {
		if wanted["status"] == nil && object["status"] != nil {
			wanted["status"] = object["status"]
		}
		before, _ := json.Marshal(object)
		c.put(path, wanted)
		if after, _ := json.Marshal(c.objects[path]); string(before) != string(after) {
			wrote("change", path)
		}
		reply(200, c.objects[path])
	}
	status := func(code int, reason string) {
		reply(code, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Failure", "reason": reason, "code": code,
			"details": map[string]any{"name": path[strings.LastIndex(path, "/")+1:]}})
	}
	at := strings.Split(strings.Trim(path, "/"), "/")
	head := 3
	if at[0] == "api" {
		head = 2
	}
	rest := at[head:]
	if len(rest) > 2 && rest[0] == "namespaces" {
		rest = rest[2:]
	}
	object := c.objects[path]
	body := map[string]any{}
	if r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodPatch {
		raw, _ := io.ReadAll(r.Body)
		if json.Unmarshal(raw, &body) != nil { // the typed clients send protobuf
			object, _, err := scheme.Codecs.UniversalDeserializer().Decode(raw, nil, nil)
			if err != nil {
				status(400, "BadRequest")
				return
			}
			body, _ = runtime.DefaultUnstructuredConverter.ToUnstructured(object)
			body["kind"] = object.GetObjectKind().GroupVersionKind().Kind
		}
	}
	switch {
	case len(rest) > 2:
		status(404, "NotFound")
	case r.Method == http.MethodPost:
		name := body["metadata"].(map[string]any)["name"].(string)
		if c.objects[path+"/"+name] != nil {
			status(409, "AlreadyExists")
			return
		}
		c.put(path+"/"+name, body)
		wrote("create", path+"/"+name)
		reply(201, body)
	case len(rest) == 1 && r.Method == http.MethodGet:
		selector, _ := labels.Parse(r.URL.Query().Get("labelSelector"))
		items := []any{}
		for _, key := range slices.Sorted(maps.Keys(c.objects)) {
			object := c.objects[key]
			own := labels.Set{}
			if marks, ok := object["metadata"].(map[string]any)["labels"].(map[string]any); ok {
				for k, v := range marks {
					own[k], _ = v.(string)
				}
			}
			if strings.HasPrefix(key, path+"/") && selector.Matches(own) {
				items = append(items, object)
			}
		}
		kind := listKinds[rest[0]]
		if kind == "" {
			kind = "List"
		}
		reply(200, map[string]any{"kind": kind, "apiVersion": strings.Join(at[1:head], "/"), "metadata": map[string]any{}, "items": items})
	case object == nil:
		status(404, "NotFound")
	case r.Method == http.MethodGet:
		reply(200, object)
	case r.Method == http.MethodDelete:
		delete(c.objects, path)
		wrote("delete", path)
		reply(200, map[string]any{"kind": "Status", "apiVersion": "v1", "status": "Success"})
	case r.Method == http.MethodPut:
		change(object, body)
	case r.Method == http.MethodPatch:
		change(object, mergePatch(object, body))
	}
}

// put also gives an object the state that whoever made it waits for.
func (c *fakeCluster) put(path string, object map[string]any) {
	metadata := object["metadata"].(map[string]any)
	metadata["uid"], metadata["resourceVersion"] = "uid", "1"
	metadata["creationTimestamp"] = "2026-01-01T00:00:00Z"
	switch object["kind"] {
	case "Subnet", "Vpc":
		ready := []any{map[string]any{"type": "Ready", "status": "True"}}
		object["status"] = map[string]any{"conditions": ready, "standby": true, "v4availableIPrange": "10.50.0.2-10.50.1.200"}
	case "Pod":
		object["status"] = map[string]any{"phase": "Running"}
	case "IptablesEIP", "IptablesFIPRule":
		object["status"] = map[string]any{"ready": true}
	}
	if object["kind"] == "SecurityGroup" { // as kube-ovn does, see rulesHash
		spec, _ := object["spec"].(map[string]any)
		object["status"] = map[string]any{"portGroup": "group", "ingressLastSyncSuccess": true, "egressLastSyncSuccess": true,
			"ingressMd5": rulesHash(spec["ingressRules"]), "egressMd5": rulesHash(spec["egressRules"])}
	}
	raw, _ := json.Marshal(object) // a copy
	var kept map[string]any
	_ = json.Unmarshal(raw, &kept)
	c.objects[path] = kept
}

// rulesHash is what kube-ovn puts in a group's status for its rules, see internal/kubevirt.
func rulesHash(rules any) string {
	list, _ := rules.([]any)
	out := make([]string, len(list))
	for i, rule := range list {
		r, _ := rule.(map[string]any)
		for n, key := range []string{"ipVersion", "localAddress", "policy", "portRangeMax", "portRangeMin", "priority", "protocol", "remoteAddress",
			"remoteSecurityGroup", "remoteType", "sourcePortRangeMax", "sourcePortRangeMin"} {
			name := []string{"IPVersion", "LocalAddress", "Policy", "PortRangeMax", "PortRangeMin", "Priority", "Protocol", "RemoteAddress",
				"RemoteSecurityGroup", "RemoteType", "SourcePortRangeMax", "SourcePortRangeMin"}[n]
			value := `"` + fmt.Sprint(r[key]) + `"`
			if r[key] == nil {
				value = `""`
			}
			if strings.Contains(name, "PortRange") || name == "Priority" {
				if value = strings.Trim(value, `"`); value == "" {
					value = "0"
				}
			}
			out[i] += "," + name + ":" + value
		}
		out[i] = "{" + out[i][1:] + "}"
	}
	return fmt.Sprintf("%x", md5.Sum([]byte("["+strings.Join(out, ",")+"]")))
}

func mergePatch(object, patch map[string]any) map[string]any {
	merged := maps.Clone(object)
	if merged == nil {
		merged = map[string]any{}
	}
	for key, value := range patch {
		if inner, ok := value.(map[string]any); ok {
			old, _ := merged[key].(map[string]any)
			merged[key] = mergePatch(old, inner)
		} else if value == nil {
			delete(merged, key)
		} else {
			merged[key] = value
		}
	}
	return merged
}

// takeWrites returns what was written since the last time, each object once.
func (c *fakeCluster) takeWrites() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	writes := slices.Compact(slices.Sorted(slices.Values(c.writes)))
	c.writes = nil
	return writes
}

// edit changes the object whose path ends so.
func (c *fakeCluster) edit(t *testing.T, end string, change func(object map[string]any)) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	for path, object := range c.objects {
		if strings.HasSuffix(path, end) {
			change(object)
			return
		}
	}
	t.Fatalf("the cluster has no %s", end)
}

// removeAll takes away every object that names one of ids.
func (c *fakeCluster) removeAll(t *testing.T, ids ...string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	was := len(c.objects)
	for path, object := range c.objects {
		raw, _ := json.Marshal(object)
		if slices.ContainsFunc(ids, func(id string) bool { return strings.Contains(path+string(raw), id) }) {
			delete(c.objects, path)
		}
	}
	if len(c.objects) == was {
		t.Fatalf("the cluster has nothing of %v", ids)
	}
}

func (c *fakeCluster) remove(t *testing.T, end string) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	was := len(c.objects)
	maps.DeleteFunc(c.objects, func(path string, _ map[string]any) bool { return strings.HasSuffix(path, end) })
	if len(c.objects) == was {
		t.Fatalf("the cluster has no %s", end)
	}
}

// copy makes an object like the one whose path ends so.
func (c *fakeCluster) copy(t *testing.T, end, name string) {
	t.Helper()
	c.edit(t, end, func(object map[string]any) {
		raw, _ := json.Marshal(object)
		var made map[string]any
		_ = json.Unmarshal(raw, &made)
		made["metadata"].(map[string]any)["name"] = name
		for path := range c.objects {
			if strings.HasSuffix(path, end) {
				c.objects[path[:strings.LastIndex(path, "/")+1]+name] = made
				return
			}
		}
	})
}

type runningAPI struct {
	t      *testing.T
	base   string
	client *http.Client
	log    string
	stop   func()
}

func startAPI(t *testing.T, databaseURL, kubeconfig string, env ...string) *runningAPI {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	listener.Close()
	out, err := os.Create(filepath.Join(t.TempDir(), "log"))
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), append([]string{"FJORD_TEST_RUN_API=1", "FJORD_API_ADDR=" + addr, "DATABASE_URL=" + databaseURL, "KUBECONFIG=" + kubeconfig,
		"FJORD_BOOTSTRAP_ADMIN_PASSWORD=read-only-test", "FJORD_BOOTSTRAP_ADMIN_KEEP_PASSWORD=true", "FJORD_COOKIE_SECURE=false",
		"FJORD_KUBEVIRT_ENABLED=true", "FJORD_NETWORK_PROVISIONING_ENABLED=true", "FJORD_EGRESS_MODE=node", "FJORD_FLOATING_IP_RANGE=203.0.113.10-203.0.113.20",
		"FJORD_VM_DNS_SERVERS=192.0.2.53"}, env...)...)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	jar, _ := cookiejar.New(nil)
	api := &runningAPI{t: t, base: "http://" + addr + "/api/v1", client: &http.Client{Jar: jar, Timeout: 90 * time.Second}, log: out.Name()}
	api.stop = func() {
		once.Do(func() {
			_ = cmd.Process.Signal(syscall.SIGTERM)
			_ = cmd.Wait()
			out.Close()
			if t.Failed() {
				t.Logf("the api's log:\n%s", api.output())
			}
		})
	}
	t.Cleanup(api.stop)
	for deadline := time.Now().Add(60 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if answer, err := api.client.Get("http://" + addr + "/healthz"); err == nil {
			answer.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the api does not start:\n%s", api.output())
		}
	}
	api.do("POST", "/auth/login", `{"id":"admin","password":"read-only-test"}`)
	return api
}

func (a *runningAPI) output() string {
	raw, _ := os.ReadFile(a.log)
	return string(raw)
}

func (a *runningAPI) do(method, path, body string) map[string]any {
	a.t.Helper()
	request, _ := http.NewRequest(method, a.base+path, strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	answer, err := a.client.Do(request)
	if err != nil {
		a.t.Fatal(err)
	}
	defer answer.Body.Close()
	raw, _ := io.ReadAll(answer.Body)
	if answer.StatusCode/100 != 2 {
		a.t.Fatalf("%s %s: %d: %s", method, path, answer.StatusCode, raw)
	}
	var out struct{ Data map[string]any }
	_ = json.Unmarshal(raw, &out)
	return out.Data
}

func (a *runningAPI) ask(method, path string) (int, string) {
	a.t.Helper()
	request, _ := http.NewRequest(method, a.base+path, nil)
	answer, err := a.client.Do(request)
	if err != nil {
		a.t.Fatal(err)
	}
	defer answer.Body.Close()
	raw, _ := io.ReadAll(answer.Body)
	return answer.StatusCode, string(raw)
}

// contents is all that is in a database but for who logged in.
func contents(t *testing.T, databaseURL string) map[string]string {
	t.Helper()
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, databaseURL)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	rows, err := conn.Query(ctx, `SELECT tablename FROM pg_tables WHERE schemaname = 'public'`)
	if err != nil {
		t.Fatal(err)
	}
	tables, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	all := map[string]string{}
	for _, table := range tables {
		var text string
		name := pgx.Identifier{table}.Sanitize()
		if err := conn.QueryRow(ctx, `SELECT coalesce(string_agg(r::text, E'\n' ORDER BY r::text), '') FROM `+name+` r`).Scan(&text); err != nil {
			t.Fatal(err)
		}
		all[table] = text
	}
	return all
}

// An API with an older database that is read only changes neither the cluster nor the database, and its list is what an
// API that may write then does.
func TestReadOnlyTellsWhatWouldChange(t *testing.T) {
	admin := os.Getenv("FJORD_STORE_TEST_DATABASE_URL")
	if admin == "" {
		t.Skip("FJORD_STORE_TEST_DATABASE_URL is required")
	}
	if testing.Short() {
		t.Skip("takes minutes")
	}
	ctx := context.Background()
	conn, err := pgx.Connect(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close(ctx) })
	name := fmt.Sprintf("read_only_test_%d", time.Now().UnixNano())
	if _, err := conn.Exec(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, name := range []string{name, name + "_look"} {
			if _, err := conn.Exec(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
				t.Error(err)
			}
		}
	})
	at, _ := url.Parse(admin)
	at.Path = "/" + name
	database := at.String()

	cluster := &fakeCluster{objects: map[string]map[string]any{}}
	cluster.put("/apis/kubeovn.io/v1/subnets/ovn-vpc-external-network", map[string]any{"apiVersion": "kubeovn.io/v1", "kind": "Subnet", "metadata": map[string]any{"name": "ovn-vpc-external-network"}})
	server := httptest.NewServer(cluster)
	defer server.Close()
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, fmt.Appendf(nil, `{"apiVersion":"v1","kind":"Config","clusters":[{"name":"c","cluster":{"server":%q}}],"contexts":[{"name":"c","context":{"cluster":"c","user":""}}],"current-context":"c"}`, server.URL), 0o600); err != nil {
		t.Fatal(err)
	}

	api := startAPI(t, database, kubeconfig)
	project := "/projects/platform"
	network := api.do("POST", project+"/networks", `{"name":"net","cidr":"10.50.0.0/16"}`)["id"].(string)
	subnet := api.do("POST", project+"/networks/"+network+"/subnets", `{"name":"pub","cidr":"10.50.0.0/24","type":"public"}`)["id"].(string)
	sql := func(statement string, args ...any) {
		t.Helper()
		conn, err := pgx.Connect(ctx, database)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close(ctx)
		if _, err := conn.Exec(ctx, statement, args...); err != nil {
			t.Fatal(err)
		}
	}
	sql(`INSERT INTO images (id, project_id, name, os_type, source_url, status) VALUES ('img', 'platform', 'img', 'linux', 'https://example.invalid/a.qcow2', 'Ready')`)
	sql(`INSERT INTO containers (id, project_id, subnet_id, name, image, cpu_millis, memory_bytes, private_ip, restart_policy, command, env)
		VALUES ('ctr-web', 'platform', $1, 'web', 'nginx:1', 500, 536870912, '10.50.0.77', 'always', '{}', '[]')`, subnet)
	var machine string
	if err := func() error {
		conn, err := pgx.Connect(ctx, database)
		if err != nil {
			return err
		}
		defer conn.Close(ctx)
		return conn.QueryRow(ctx, `SELECT id FROM machine_types ORDER BY id LIMIT 1`).Scan(&machine)
	}(); err != nil {
		t.Fatal(err)
	}
	id := func(made map[string]any) string { return made["id"].(string) }
	group := id(api.do("POST", project+"/security-groups", `{"name":"web","networkId":"`+network+`"}`))
	api.do("POST", project+"/security-groups/"+group+"/rules", `{"rules":[{"direction":"inbound","protocol":"tcp","portMin":22,"portMax":22,"remoteCidr":"0.0.0.0/0"}]}`)
	vm := func(name string) string {
		return id(api.do("POST", project+"/vms", `{"name":"`+name+`","imageId":"img","machineTypeId":"`+machine+`","subnetId":"`+subnet+`","securityGroupIds":["`+group+`"]}`))
	}
	one := vm("one")
	two := vm("two")
	address := api.do("POST", project+"/floating-ips", `{}`)
	volume := id(api.do("POST", project+"/volumes", `{"name":"data","sizeGiB":1}`))
	sql(`INSERT INTO container_security_groups (container_id, security_group_id) VALUES ('ctr-web', $1)`, group)
	going := id(api.do("POST", project+"/load-balancers", `{"name":"going","subnetId":"`+subnet+`","listeners":[{"port":80,"targetPort":80}]}`))
	balancer := id(api.do("POST", project+"/load-balancers", `{"name":"lb","subnetId":"`+subnet+`","listeners":[{"port":80,"targetPort":80}]}`))
	api.do("PUT", project+"/floating-ips/"+id(address)+"/target", `{"type":"load_balancer","id":"`+balancer+`"}`)
	goneNetwork := api.do("POST", project+"/networks", `{"name":"gone","cidr":"10.60.0.0/16"}`)["id"].(string)
	goneSubnet := api.do("POST", project+"/networks/"+goneNetwork+"/subnets", `{"name":"pub","cidr":"10.60.0.0/24","type":"public"}`)["id"].(string)
	goneBalancer := id(api.do("POST", project+"/load-balancers", `{"name":"gone","subnetId":"`+goneSubnet+`","listeners":[{"port":80,"targetPort":80}]}`))
	goneGroup := id(api.do("POST", project+"/security-groups", `{"name":"gone","networkId":"`+goneNetwork+`"}`))
	goneVM := id(api.do("POST", project+"/vms", `{"name":"gone","imageId":"img","machineTypeId":"`+machine+`","subnetId":"`+goneSubnet+`","securityGroupIds":["`+goneGroup+`"]}`))
	sql(`INSERT INTO containers (id, project_id, subnet_id, name, image, cpu_millis, memory_bytes, private_ip, restart_policy, command, env)
		VALUES ('ctr-gone', 'platform', $1, 'gone', 'nginx:1', 500, 536870912, '10.60.0.77', 'always', '{}', '[]')`, goneSubnet)
	sql(`INSERT INTO container_security_groups (container_id, security_group_id) VALUES ('ctr-gone', $1)`, goneGroup)
	sql(`INSERT INTO load_balancer_targets (load_balancer_id, port, vm_id) VALUES ($1, 80, $2)`, goneBalancer, goneVM)
	time.Sleep(20 * time.Second) // until the loops did their part
	api.stop()
	sql(`UPDATE images SET cache_status = 'Failed'`) // there is no CDI here to finish them
	sql(`UPDATE virtual_machines SET status = 'Deleting' WHERE id = $1`, two)
	sql(`UPDATE load_balancers SET deleting = true WHERE id = $1`, going)
	sql(`UPDATE volumes SET disk_generation = 1 WHERE id = $1`, volume)

	// The cluster goes on, and the database is now one from before.
	cluster.copy(t, "/datavolumes/"+volume+"-volume", volume+"-volume-r1")
	cluster.remove(t, "/pods/fjord-ctr-web")
	cluster.edit(t, "/virtualmachines/"+one, func(o map[string]any) {
		template := o["spec"].(map[string]any)["template"].(map[string]any)["metadata"].(map[string]any)
		annotations := template["annotations"].(map[string]any)
		for key := range annotations {
			if strings.HasSuffix(key, ".kubernetes.io/security_groups") {
				annotations[key] = "fjord-sg-new"
				return
			}
		}
		t.Error("the VM has no security groups")
	})
	cluster.edit(t, "/iptables-fip-rules/fjord-fip-203-0-113-10", func(o map[string]any) {
		o["spec"].(map[string]any)["internalIp"] = "10.50.0.99"
	})
	cluster.edit(t, "/subnets/fjord-subnet-"+subnet, func(o map[string]any) {
		o["spec"].(map[string]any)["excludeIps"] = []any{"10.50.0.1"}
	})
	cluster.edit(t, "/security-groups/fjord-lb-"+strings.TrimPrefix(balancer, "lb-"), func(o map[string]any) {
		o["spec"].(map[string]any)["ingressRules"] = []any{}
	})
	cluster.copy(t, "/security-groups/"+strings.Replace(group, "sg-", "fjord-sg-", 1), "fjord-sg-new")
	cluster.edit(t, "/security-groups/"+strings.Replace(group, "sg-", "fjord-sg-", 1), func(o map[string]any) {
		o["spec"].(map[string]any)["ingressRules"] = []any{}
	})

	// This VPC was deleted since.
	cluster.removeAll(t, goneNetwork, goneBalancer, goneVM, "ctr-gone")

	cluster.takeWrites()
	before := contents(t, database)
	api = startAPI(t, database, kubeconfig, "FJORD_READ_ONLY=on")
	if answer, err := api.client.Post(api.base+project+"/volumes", "application/json", strings.NewReader(`{"name":"no","sizeGiB":1}`)); err != nil || answer.StatusCode != 503 {
		t.Errorf("a change is not refused: %v %v", answer, err)
	}
	// Every loop's rounds, the later ones included, take this long at least. The list says when none is missing.
	time.Sleep(90 * time.Second)
	for deadline := time.Now().Add(2 * time.Minute); !strings.Contains(api.output(), "read only: the list is complete") && time.Now().Before(deadline); {
		time.Sleep(time.Second)
	}
	if writes := cluster.takeWrites(); len(writes) > 0 {
		t.Errorf("wrote to the cluster: %v", writes)
	}
	api.stop()
	if after := contents(t, database); !maps.Equal(before, after) {
		t.Error("the database changed")
	}
	out := api.output()
	if !strings.Contains(out, "read only: the list is complete") || strings.Contains(out, "NOT complete") {
		t.Errorf("the list is not complete:\n%s", out)
	}
	for _, what := range []string{"dns sync: [^|]*" + goneNetwork, "load balancer sync: [^|]*" + goneBalancer} {
		if !regexp.MustCompile("cannot be done: .*" + what).MatchString(out) {
			t.Errorf("does not say that %s cannot be done:\n%s", what, out)
		}
	}
	var told []string
	for _, line := range regexp.MustCompile(`would (create|change|delete) [A-Z]\S* ([^\s:]+)`).FindAllStringSubmatch(out, -1) {
		told = append(told, line[1]+" "+line[2])
	}
	slices.Sort(told)
	if !slices.Contains(told, "change "+one) {
		t.Errorf("says nothing of the VM with another security group: %v", told)
	}

	// An API that may write does just that.
	api = startAPI(t, database, kubeconfig)
	api.do("GET", project+"/volumes", "") // which removes the disks no volume uses
	time.Sleep(75 * time.Second)
	did := cluster.takeWrites()
	// A busy machine takes longer to do all that was told.
	for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline) && slices.ContainsFunc(told, func(what string) bool { return !slices.Contains(did, what) }); {
		time.Sleep(time.Second)
		did = slices.Compact(slices.Sorted(slices.Values(append(did, cluster.takeWrites()...))))
	}
	// What is only in the database can be deleted as always, in the order docs/database-restore.md gives.
	for _, path := range []string{"/load-balancers/" + goneBalancer, "/vms/" + goneVM, "/containers/ctr-gone", "/networks/" + goneNetwork + "/subnets/" + goneSubnet, "/networks/" + goneNetwork} {
		status, answer := 0, ""
		for deadline := time.Now().Add(60 * time.Second); status != 204 && status != 404 && time.Now().Before(deadline); time.Sleep(time.Second) {
			status, answer = api.ask("DELETE", project+path)
		}
		if status != 204 && status != 404 {
			t.Errorf("delete %s, which the cluster does not have: %d %s", path, status, answer)
		}
	}
	api.stop()
	if !slices.Equal(did, slices.Compact(told)) {
		t.Errorf("told of\n%s\n\nand did\n%s\n\n%s", strings.Join(told, "\n"), strings.Join(did, "\n"), out)
	}
}
