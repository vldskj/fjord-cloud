package httpapi

import (
	"bytes"
	"context"
	"errors"
	"log"
	"maps"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

// fakeAccess is the part of fakeKubernetes about who can use a cluster. Its accounts are by cluster and user.
type fakeAccess struct {
	accessMu    sync.Mutex
	rows        map[string]domain.KubernetesAccess
	accounts    map[string]string
	accountsN   int
	accessErr   map[string]error // by cluster: it does not answer
	refuses     string           // a policy that keeps every account
	hangs       chan struct{}    // k8s-prod answers once this is closed
	adminOpen   bool             // when it is looked at, each time
	afterIssued func()
	breaks      string // looking at this cluster panics
}

func (f *fakeAccess) access(do func()) {
	f.accessMu.Lock()
	defer f.accessMu.Unlock()
	if f.rows == nil {
		f.rows, f.accounts = map[string]domain.KubernetesAccess{}, map[string]string{}
	}
	do()
}

func (f *fakeAccess) row(key string) (a domain.KubernetesAccess, ok bool) {
	f.access(func() { a, ok = f.rows[key] })
	return a, ok
}

func (f *fakeAccess) account(key string) (uid string) {
	f.access(func() { uid = f.accounts[key] })
	return uid
}

// loses takes the project away from a user.
func (f *fakeAccess) loses(key string) {
	f.access(func() { a := f.rows[key]; a.Allowed = false; f.rows[key] = a })
}

func (f *fakeAccess) ListKubernetesAccess(_ context.Context, id string) (list []domain.KubernetesAccess, _ error) {
	f.access(func() {
		for _, key := range slices.Sorted(maps.Keys(f.rows)) {
			if strings.HasPrefix(key, id+"/") {
				list = append(list, f.rows[key])
			}
		}
	})
	return list, nil
}
func (f *fakeAccess) StartKubernetesAccess(_ context.Context, id, user string) error {
	f.access(func() {
		if _, ok := f.rows[id+"/"+user]; !ok {
			f.rows[id+"/"+user] = domain.KubernetesAccess{UserID: user, DisplayName: "name of " + user, Allowed: true}
		}
	})
	return nil
}
func (f *fakeAccess) SetKubernetesAccess(_ context.Context, id, user, read, uid string, expires time.Time) (err error) {
	f.access(func() {
		a := f.rows[id+"/"+user]
		if a.AccountUID != read {
			err = storepkg.ErrNotFound
			return
		}
		a.AccountUID, a.ExpiresAt = uid, expires
		f.rows[id+"/"+user] = a
	})
	return err
}
func (f *fakeAccess) ResetKubernetesAccess(_ context.Context, id string) error {
	f.access(func() {
		for key, a := range f.rows {
			if strings.HasPrefix(key, id+"/") {
				a.AccountUID = ""
				f.rows[key] = a
			}
		}
	})
	return nil
}
func (f *fakeAccess) DeleteKubernetesAccess(ctx context.Context, id, user string) error {
	f.access(func() { delete(f.rows, id+"/"+user) })
	return ctx.Err()
}

func (f *fakeKubernetes) IssueKubeconfig(_ context.Context, id, user, keep string) (domain.KubernetesKubeconfig, error) {
	if s := f.states[id]; s == nil || s.Version == "" {
		return domain.KubernetesKubeconfig{}, kubevirt.ErrNoKubeconfig
	}
	if err := f.accessErr[id]; err != nil {
		return domain.KubernetesKubeconfig{}, err
	}
	var uid string
	f.access(func() {
		if uid = f.accounts[id+"/"+user]; uid == "" || uid != keep {
			f.accountsN++
			uid = strings.Repeat("u", f.accountsN)
			f.accounts[id+"/"+user] = uid
		}
	})
	if f.afterIssued != nil {
		f.afterIssued()
	}
	return domain.KubernetesKubeconfig{Content: []byte("token: hush"), AccountUID: uid, ExpiresAt: time.Date(2027, 3, 27, 0, 0, 0, 0, time.UTC)}, nil
}

func (f *fakeKubernetes) KeepAccess(_ context.Context, id string, known map[string]string) (domain.KubernetesAccessState, error) {
	state := domain.KubernetesAccessState{Failures: map[string]domain.KubernetesAccessFailure{}, OthersUnknown: true, AccountsUnknown: true}
	if f.breaks == id {
		panic("broken cluster")
	}
	if f.hangs != nil && id == "k8s-prod" {
		<-f.hangs
	}
	if err := f.accessErr[id]; err != nil {
		return state, err
	}
	state.AdminClosed, state.AdminWasOpen = true, f.adminOpen
	state.AccountsUnknown, state.OthersUnknown, state.Others = false, false, []domain.KubernetesAdminGrant{{Name: "ci", Subjects: []string{"default/ci"}}}
	f.access(func() {
		for key, uid := range f.accounts {
			user, ok := strings.CutPrefix(key, id+"/")
			if ok && known[user] != uid {
				if f.refuses != "" {
					state.Failures[user] = domain.KubernetesAccessFailure{Reason: "REFUSED", By: f.refuses}
					continue
				}
				delete(f.accounts, key)
				if _, ok := known[user]; !ok {
					state.Strays = append(state.Strays, "fjord-"+user+"-user")
				}
			}
		}
		for user := range known {
			if f.accounts[id+"/"+user] == "" {
				state.Removed = append(state.Removed, user)
			}
		}
	})
	return state, nil
}

// kubeconfig asks for one as a user.
func (f kubernetesFixture) kubeconfig(user, body string) (int, *httptest.ResponseRecorder) {
	return f.as(user, "POST", clusterPath+"/kubeconfig", body)
}

func (f kubernetesFixture) as(user, method, path, body string) (int, *httptest.ResponseRecorder) {
	r := httptest.NewRequest(method, "/api/v1/projects/platform"+path, strings.NewReader(body))
	if user != "" {
		r = r.WithContext(context.WithValue(r.Context(), accountKey{}, currentAccount{user: domain.User{ID: user, Role: map[string]string{"root": domain.RoleAdmin}[user]}}))
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, r)
	return w.Code, w
}

func (f kubernetesFixture) look() { f.loop.access.round(context.Background()).Wait() }

func TestKubeconfigOfEachMember(t *testing.T) {
	f := newKubernetesFixture(t).up()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	if code, _ := f.kubeconfig("", "{}"); code != 401 {
		t.Errorf("nobody: %d", code)
	}
	code, w := f.kubeconfig("minji", "")
	if code != 200 || !strings.Contains(w.Body.String(), "hush") || w.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("%d %v", code, w.Header())
	}
	if !strings.Contains(logged.String(), "k8s-prod was made for minji") || strings.Contains(logged.String(), "hush") {
		t.Errorf("logged %q", logged.String())
	}
	first := f.k.account("k8s-prod/minji")
	f.kubeconfig("minji", "{}")
	if f.k.account("k8s-prod/minji") != first {
		t.Error("another download ended the one before")
	}
	f.kubeconfig("minji", `{"renew":true}`)
	if got := f.k.account("k8s-prod/minji"); got == first {
		t.Error("renewing kept the account")
	}
	f.kubeconfig("jisu", "{}")
	f.look()
	for user, want := range map[string]string{"minji": `"mine":{"expiresAt":"2027-03-27T00:00:00Z"},"stuck":[],"unchecked":false,"removed":[],"admins":[{"name":"ci"`, "someone": `"mine":null`} {
		for _, path := range []string{clusterPath, "/kubernetes-clusters"} {
			if _, w := f.as(user, "GET", path, ""); !strings.Contains(w.Body.String(), want) || !strings.Contains(w.Body.String(), `"adminsUnknown":false`) {
				t.Errorf("%s %s: %s", user, path, w.Body)
			}
		}
	}
	if f.k.account("k8s-prod/minji") == "" || f.k.account("k8s-prod/jisu") == "" {
		t.Error("a member's account went")
	}
}

func TestLostProjectEndsAccess(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.kubeconfig("minji", "{}")
	f.kubeconfig("jisu", "{}")
	f.k.loses("k8s-prod/minji")

	f.k.refuses = "keep-rbac"
	f.look()
	stuck := func(want string) {
		t.Helper()
		if _, w := f.as("jisu", "GET", clusterPath, ""); !strings.Contains(w.Body.String(), want) {
			t.Errorf("got %s, want %s", w.Body, want)
		}
	}
	stuck(`"stuck":[{"userId":"minji","displayName":"name of minji","reason":"REFUSED","by":"keep-rbac"}]`)
	f.k.refuses, f.k.accessErr = "", map[string]error{"k8s-prod": errors.New("no answer")}
	f.look()
	stuck(`"stuck":[{"userId":"minji","displayName":"name of minji","reason":"UNREACHABLE","by":""}],"unchecked":true,"removed":[],"admins":[{"name":"ci","subjects":["default/ci"]}],"adminsUnknown":true`)
	f.k.accessErr = nil
	f.look()
	stuck(`"stuck":[]`)
	if _, ok := f.k.row("k8s-prod/minji"); ok || f.k.account("k8s-prod/minji") != "" || f.k.account("k8s-prod/jisu") == "" {
		t.Errorf("rows %v accounts %v", f.k.rows, f.k.accounts)
	}
}

// Somebody loses the project while their kubeconfig is made.
func TestLostProjectWhileIssued(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.afterIssued = func() { f.k.loses("k8s-prod/minji") }
	if code, w := f.kubeconfig("minji", "{}"); code != 404 || strings.Contains(w.Body.String(), "hush") {
		t.Errorf("%d %s", code, w.Body)
	}
	f.look()
	if f.k.account("k8s-prod/minji") != "" {
		t.Error("the account stays")
	}
}

func TestFailedIssue(t *testing.T) {
	f := newKubernetesFixture(t).up()
	for text, want := range map[string]string{"etcdserver: mvcc: database space exceeded": "KUBERNETES_STORAGE_FULL", "no answer": "KUBERNETES_ACCESS_FAILED"} {
		f.k.accessErr = map[string]error{"k8s-prod": errors.New(text)}
		if code, w := f.kubeconfig("minji", "{}"); code < 400 || !strings.Contains(w.Body.String(), want) {
			t.Errorf("%s: %d %s", text, code, w.Body)
		}
	}
	f.look() // nobody is told that minji, who never got one, still has one
	if _, w := f.as("minji", "GET", clusterPath, ""); !strings.Contains(w.Body.String(), `"mine":null,"stuck":[]`) {
		t.Errorf("%s", w.Body)
	}
	f.k.accessErr = nil
	f.look()
	if _, ok := f.k.row("k8s-prod/minji"); ok {
		t.Error("the row of what was begun stays")
	}
}

func TestResetKubeconfigs(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.kubeconfig("minji", "{}")
	f.kubeconfig("jisu", "{}")
	if code, _ := f.as("minji", "DELETE", clusterPath+"/kubeconfigs", ""); code != 403 {
		t.Errorf("reset by a member: %d", code)
	}
	if code, _ := f.as("root", "DELETE", clusterPath+"/kubeconfigs", ""); code != 202 {
		t.Errorf("reset: %d", code)
	}
	select {
	case <-f.loop.access.woken:
	default:
		t.Error("nothing looks at the clusters soon")
	}
	f.kubeconfig("jisu", "{}") // before the look; this one is new and stays
	f.look()
	if f.k.account("k8s-prod/minji") != "" || f.k.account("k8s-prod/jisu") == "" {
		t.Errorf("accounts %v", f.k.accounts)
	}
}

// All are ended while the cluster does not answer: that is said at once, and somebody who gets one meanwhile gets nothing
// that stays.
func TestResetWhileTheClusterIsSlow(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.kubeconfig("minji", "{}")
	f.kubeconfig("jisu", "{}")
	f.k.hangs = make(chan struct{})
	look := f.loop.access.round(context.Background()) // holds the cluster
	if code, _ := f.as("root", "DELETE", clusterPath+"/kubeconfigs", ""); code != 202 {
		t.Errorf("reset: %d", code)
	}
	for _, user := range []string{"minji", "jisu"} {
		if _, w := f.as("root", "GET", clusterPath, ""); !strings.Contains(w.Body.String(), `{"userId":"`+user+`","displayName":"name of `+user+`","reason":"PENDING"`) {
			t.Errorf("not said of %s: %s", user, w.Body)
		}
	}
	close(f.k.hangs)
	look.Wait()
	f.look()
	if _, w := f.as("root", "GET", clusterPath, ""); f.k.account("k8s-prod/minji") != "" || !strings.Contains(w.Body.String(), `"stuck":[]`) {
		t.Errorf("%v %s", f.k.accounts, w.Body)
	}

	f.kubeconfig("minji", "{}")
	f.k.afterIssued = func() { _ = f.k.ResetKubernetesAccess(context.Background(), "k8s-prod") }
	if code, w := f.kubeconfig("minji", "{}"); code != 502 || strings.Contains(w.Body.String(), "hush") {
		t.Errorf("made while all are ended: %d %s", code, w.Body)
	}
	f.look()
	if f.k.account("k8s-prod/minji") != "" {
		t.Error("its account stays")
	}
}

// Something in the cluster gives the administrator's certificate its rights back between the looks.
func TestAdminComesBack(t *testing.T) {
	f := newKubernetesFixture(t).up()
	said := func(when string, want bool) {
		t.Helper()
		if _, w := f.as("minji", "GET", clusterPath, ""); strings.Contains(w.Body.String(), `"reason":"RESTORED"`) != want {
			t.Errorf("%s: %s", when, w.Body)
		}
	}
	f.k.adminOpen = true
	f.look()
	said("a new cluster", false)
	f.look()
	said("open again", true)
	f.k.accessErr = map[string]error{"k8s-prod": errors.New("no answer")}
	f.look()
	said("no answer", true)
	f.k.accessErr = nil
	f.look()
	said("open once more", true)
	f.k.adminOpen = false
	now := time.Now()
	f.loop.access.now = func() time.Time { return now }
	now = now.Add(59 * time.Minute)
	f.look()
	said("closed for a while", true)
	now = now.Add(2 * time.Minute)
	f.look()
	said("stays closed", false)

	// An account that no member had is named as long, also when it does not come back.
	f.k.access(func() { f.k.accounts["k8s-prod/ghost"] = "g" })
	f.look()
	f.look()
	named := func() bool {
		_, w := f.as("minji", "GET", clusterPath, "")
		return strings.Contains(w.Body.String(), `"removed":["fjord-ghost-user"]`)
	}
	if !named() {
		t.Error("the account that went is not named")
	}
	now = now.Add(61 * time.Minute)
	f.look()
	if named() {
		t.Error("the account is named for ever")
	}
}

// A cluster whose users keep it from answering does not hold up the others, nor later looks at them.
func TestSlowClusterHoldsNobodyUp(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.clusters = append(f.k.clusters, domain.KubernetesCluster{ID: "k8s-other", ProjectID: "platform", Name: "other"})
	f.k.access(func() {
		for _, id := range []string{"k8s-prod", "k8s-other"} {
			f.k.rows[id+"/minji"], f.k.accounts[id+"/minji"] = domain.KubernetesAccess{UserID: "minji", AccountUID: "a", Allowed: true}, "a"
		}
	})
	f.k.hangs = make(chan struct{})
	first := f.loop.access.round(context.Background())
	f.k.loses("k8s-other/minji")
	f.k.loses("k8s-prod/minji")
	f.loop.access.round(context.Background())
	deadline := time.Now().Add(5 * time.Second)
	for f.k.account("k8s-other/minji") != "" && time.Now().Before(deadline) {
		f.loop.access.round(context.Background())
		time.Sleep(time.Millisecond)
	}
	if f.k.account("k8s-other/minji") != "" || f.k.account("k8s-prod/minji") == "" {
		t.Errorf("accounts %v", f.k.accounts)
	}
	close(f.k.hangs)
	first.Wait() // it looks once more, as it was asked to meanwhile
	if f.k.account("k8s-prod/minji") != "" {
		t.Error("the change during the look was missed")
	}
}

func TestAccessChangedIsCalled(t *testing.T) {
	calls := 0
	a := newAccountTest(t, NewRouter("test", &fakeCatalogStore{}), AccountOptions{AccessChanged: func() { calls++ }})
	for i, request := range [][3]string{
		{"PATCH", "/api/v1/admin/users/member", `{"disabled":true}`},
		{"DELETE", "/api/v1/admin/projects/mine/members/member", ""},
		{"DELETE", "/api/v1/admin/users/member", ""},
	} {
		if w := a.send("root", request[0], request[1], request[2]); w.Code >= 300 || calls != i+1 {
			t.Errorf("%v: %d %s, %d calls", request, w.Code, w.Body, calls)
		}
	}
}

func TestOnlyAdminsAreToldTheScript(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.held = &domain.KubernetesMaintenance{Script: "upgrade-etcd.sh", Since: time.Now()}
	for user, told := range map[string]bool{"minji": false, "root": true} {
		code, w := f.as(user, "DELETE", clusterPath, "")
		if code != 409 || strings.Contains(w.Body.String(), "upgrade-etcd.sh") != told {
			t.Errorf("%s: %d %s", user, code, w.Body)
		}
	}
}

// The list of what a restored database would do is complete only once every cluster was looked at.
func TestAccessLoopIsDoneAfterEveryCluster(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.clusters = append(f.k.clusters, domain.KubernetesCluster{ID: "k8s-other", ProjectID: "platform", Name: "other"})
	f.k.hangs = make(chan struct{})
	readonly.Enable("kubernetes access")
	t.Cleanup(readonly.Disable)
	var out bytes.Buffer
	log.SetOutput(&out)
	defer log.SetOutput(os.Stderr)
	summary := func() string {
		f.loop.access.mu.Lock() // the looks log under it
		defer f.loop.access.mu.Unlock()
		out.Reset()
		readonly.Summarize()
		return out.String()
	}
	look := f.loop.access.round(context.Background())
	otherDone := func() bool {
		f.loop.access.mu.Lock()
		defer f.loop.access.mu.Unlock()
		return !f.loop.access.running["k8s-other"]
	}
	for deadline := time.Now().Add(5 * time.Second); !otherDone() && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if got := summary(); !strings.Contains(got, "NOT complete: kubernetes access: cluster k8s-prod: not looked at yet") || strings.Contains(got, "k8s-other") {
		t.Errorf("with one still to look at: %q", got)
	}
	close(f.k.hangs)
	look.Wait()
	if got := summary(); !strings.Contains(got, "the list is complete") {
		t.Errorf("after both: %q", got)
	}
}

// A panic at one cluster is that cluster's failure: the others are looked at, and it is again in the next round.
func TestPanicAtOneClustersAccess(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.k.clusters = append(f.k.clusters, domain.KubernetesCluster{ID: "k8s-other", ProjectID: "platform", Name: "other"})
	f.k.access(func() {
		for _, id := range []string{"k8s-prod", "k8s-other"} {
			f.k.rows[id+"/minji"], f.k.accounts[id+"/minji"] = domain.KubernetesAccess{UserID: "minji", AccountUID: "a"}, "a"
		}
	})
	logged := collectLog(t)
	f.k.breaks = "k8s-prod"
	f.look()
	if f.k.account("k8s-other/minji") != "" || f.k.account("k8s-prod/minji") == "" {
		t.Errorf("accounts %v", f.k.accounts)
	}
	if !strings.Contains(logged.String(), `cluster k8s-prod: "panic: broken cluster"`) {
		t.Errorf("logged %s", logged)
	}
	f.k.breaks = ""
	f.look()
	if f.k.account("k8s-prod/minji") != "" || !strings.Contains(logged.String(), "cluster k8s-prod: no longer fails") {
		t.Errorf("accounts %v, logged %s", f.k.accounts, logged)
	}
}

type brokenClusterList struct {
	*fakeKubernetes
	left int
}

func (s *brokenClusterList) ListAllKubernetesClusters(ctx context.Context) ([]domain.KubernetesCluster, error) {
	if s.left > 0 {
		s.left--
		panic("broken list")
	}
	return s.fakeKubernetes.ListAllKubernetesClusters(ctx)
}

func TestPanicInARoundOfAccess(t *testing.T) {
	f := newKubernetesFixture(t).up()
	f.loop.access.k.Store = &brokenClusterList{f.k, 1}
	logged := collectLog(t)
	ctx, cancel := context.WithCancel(context.Background())
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		f.loop.access.run(ctx, time.Millisecond)
	}()
	for deadline := time.Now().Add(5 * time.Second); !strings.Contains(logged.String(), "round: no longer fails") && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	cancel()
	<-ended
	f.loop.access.round(ctx).Wait()
	if got := logged.String(); !strings.Contains(got, "kubernetes access: round: panic: broken list") || !strings.Contains(got, "round: no longer fails") {
		t.Errorf("logged %s", got)
	}
}

// What a restored database says of access to a cluster that went or does not answer does not keep it from being used.
// Who may still have access is told by name, and nothing is told where no cluster is.
func TestAccessThatCannotBeTakenAwayOnTheList(t *testing.T) {
	silent := readonly.Impossible(errors.New("silent"))
	for _, c := range []struct {
		name     string
		err      error
		change   func(k *fakeKubernetes)
		complete bool
		told     string
	}{
		{"it went", kubevirt.ErrNoKubeconfig, func(k *fakeKubernetes) { delete(k.states, "k8s-prod") }, true, ""},
		{"it is still being made", kubevirt.ErrNoKubeconfig, func(k *fakeKubernetes) { k.states["k8s-prod"].Version = "" }, true, ""},
		{"it is there without a kubeconfig", kubevirt.ErrNoKubeconfig, nil, true, `cluster k8s-prod: "may still have access: jun, minji: the cluster has no kubeconfig yet"`},
		{"whether it is there is not known", kubevirt.ErrNoKubeconfig, func(k *fakeKubernetes) { k.stateErr = errors.New("away") }, false, `cluster k8s-prod: "away"`},
		{"it does not answer", silent, nil, true, `cluster k8s-prod: "may still have access: jun, minji: silent"`},
		{"ours does not answer", errors.New("away"), nil, false, `cluster k8s-prod: "may still have access: jun, minji: away"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newKubernetesFixture(t).up()
			f.k.access(func() {
				for user, allowed := range map[string]bool{"minji": false, "jun": false, "sora": true} {
					f.k.rows["k8s-prod/"+user] = domain.KubernetesAccess{UserID: user, AccountUID: "a", Allowed: allowed}
				}
			})
			f.k.accessErr = map[string]error{"k8s-prod": c.err}
			if c.change != nil {
				c.change(f.k)
			}
			readonly.Enable("kubernetes access")
			t.Cleanup(readonly.Disable)
			var out logBuffer
			log.SetOutput(&out)
			defer log.SetOutput(os.Stderr)
			f.look()
			readonly.Summarize()
			got := out.String()
			if strings.Contains(got, "the list is complete") != c.complete || !strings.Contains(got, c.told) || strings.Contains(got, "cannot be done") != (c.complete && c.told != "") {
				t.Errorf("%s", got)
			}
		})
	}
}
