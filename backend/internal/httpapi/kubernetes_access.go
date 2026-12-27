package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/vldskj/fjord-cloud/backend/internal/crash"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	"github.com/vldskj/fjord-cloud/backend/internal/readonly"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

const (
	kubernetesAccessInterval = 30 * time.Second
	// kubernetesAccessTimeout is for one cluster. Its users decide how long an answer takes.
	kubernetesAccessTimeout = time.Minute
)

// kubernetesAccess takes the accounts in users' clusters away from who may no longer use the project. It runs apart
// from KubernetesSync's rounds, and for each cluster apart, so that no cluster can hold it up for another.
type kubernetesAccess struct {
	k     *Kubernetes
	locks *vpcLocks
	woken chan struct{}

	mu       sync.Mutex
	failures failureLog
	failed   map[string]error
	running  map[string]bool
	// looked has the clusters that were looked at at least once.
	looked map[string]bool
	// again has the clusters that are to be looked at once more, as something changed during a look.
	again  map[string]bool
	states map[string]lookedAt
	now    func() time.Time
}

// accessWarningTime is how long something that was put right stays in sight. What undoes it may take a while each time.
const (
	accessWarningTime = time.Hour
	accessStraysShown = 20
)

// lookedAt is what is known of a cluster. A restart forgets it.
type lookedAt struct {
	domain.KubernetesAccessState
	// reopened is when the administrator's certificate last had its rights back, or could have had.
	reopened time.Time
	strays   map[string]time.Time
}

func newKubernetesAccess(k *Kubernetes, locks *vpcLocks) *kubernetesAccess {
	return &kubernetesAccess{k: k, locks: locks, woken: make(chan struct{}, 1), failures: failureLog{"kubernetes access", map[string]time.Time{}},
		failed: map[string]error{}, running: map[string]bool{}, looked: map[string]bool{}, again: map[string]bool{}, states: map[string]lookedAt{}, now: time.Now}
}

// AccessChanged is to be called when somebody may have lost a project.
func (s *KubernetesSync) AccessChanged() { s.access.wake() }

func (a *kubernetesAccess) wake() {
	select {
	case a.woken <- struct{}{}:
	default:
	}
}

func (a *kubernetesAccess) run(ctx context.Context, every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		if err := crash.Call(a.failures.loop, func() error { a.round(ctx); return nil }); err != nil {
			a.note("round", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-a.woken:
		}
	}
}

// round starts a look at every cluster and does not wait for them. The caller can.
func (a *kubernetesAccess) round(ctx context.Context) *sync.WaitGroup {
	var looks sync.WaitGroup
	listCtx, cancel := context.WithTimeout(ctx, changeTimeout)
	defer cancel()
	clusters, err := a.k.Store.ListAllKubernetesClusters(listCtx)
	if err != nil {
		a.note("read clusters", err)
		return &looks
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	there := func(id string) bool {
		return slices.ContainsFunc(clusters, func(k domain.KubernetesCluster) bool { return k.ID == id && !k.Deleting })
	}
	maps.DeleteFunc(a.states, func(id string, _ lookedAt) bool { return !there(id) })
	maps.DeleteFunc(a.looked, func(id string, _ bool) bool { return !there(id) })
	delete(a.failed, "read clusters")
	delete(a.failed, "round")
	maps.DeleteFunc(a.failed, func(what string, _ error) bool {
		id, ok := strings.CutPrefix(what, "cluster ")
		return ok && !there(id)
	})
	for _, k := range clusters {
		if k.Deleting {
			continue
		}
		if a.running[k.ID] {
			a.again[k.ID] = true
			continue
		}
		a.running[k.ID] = true
		looks.Add(1)
		go func() {
			defer looks.Done()
			for {
				a.note("cluster "+k.ID, tenantError(a.look(ctx, k.ID)))
				a.mu.Lock()
				again := a.again[k.ID] && ctx.Err() == nil
				delete(a.again, k.ID)
				if !again {
					delete(a.running, k.ID)
				}
				a.mu.Unlock()
				if !again {
					return
				}
			}
		}()
	}
	a.report()
	return &looks
}

func (a *kubernetesAccess) note(what string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.failed, what)
	if err != nil {
		a.failed[what] = err
	}
	if id, ok := strings.CutPrefix(what, "cluster "); ok {
		a.looked[id] = true
	}
	a.report()
}

var errNotLooked = errors.New("not looked at yet")

// report is to be called with mu held. The looks end one by one, so it names those that never did: without them a list
// of what would be done counts as complete.
func (a *kubernetesAccess) report() {
	all := maps.Clone(a.failed)
	for id := range a.running {
		if !a.looked[id] {
			all["cluster "+id] = errNotLooked
		}
	}
	readonly.Failures(a.failures.loop, all)
	a.failures.note(a.failed)
}

func (a *kubernetesAccess) lock(ctx context.Context, clusterID string) (func(), error) {
	return a.locks.lock(ctx, kubernetesAccessLock(clusterID))
}

// look brings the accounts in one cluster in line with who may use its project now.
func (a *kubernetesAccess) look(ctx context.Context, id string) (err error) {
	defer crash.Into(&err, "access to kubernetes cluster "+id)
	ctx, cancel := context.WithTimeout(ctx, kubernetesAccessTimeout)
	defer cancel()
	unlock, err := a.lock(ctx, id)
	if err != nil {
		return fmt.Errorf("wait for the cluster: %w", err)
	}
	defer unlock()
	rows, err := a.k.Store.ListKubernetesAccess(ctx, id)
	if err != nil {
		return fmt.Errorf("read access: %w", err)
	}
	known, had := map[string]string{}, map[string]bool{}
	for _, row := range rows {
		known[row.UserID], had[row.UserID] = "", hasToGo(row)
		if row.Allowed {
			known[row.UserID] = row.AccountUID
		}
	}
	state, err := a.k.ControlPlanes.KeepAccess(ctx, id, known)
	if errors.Is(err, kubevirt.ErrNoKubeconfig) && len(rows) == 0 {
		return nil // it is still being made
	}
	if errors.Is(err, kubevirt.ErrNoKubeconfig) && readonly.On() {
		state, stateErr := a.k.ControlPlanes.State(ctx, id)
		if stateErr != nil {
			return stateErr
		}
		if state == nil || state.Version == "" {
			return nil // it went after the backup was made, and its accounts with it
		}
		err = readonly.Impossible(err)
	}
	if state.Failures == nil {
		state.Failures = map[string]domain.KubernetesAccessFailure{}
	}
	for user, uid := range known {
		if slices.Contains(state.Removed, user) {
			// Not with ctx: what was done in the cluster may have used it up.
			saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), syncDeleteTimeout)
			err = errors.Join(err, a.k.Store.DeleteKubernetesAccess(saveCtx, id, user))
			cancel()
		} else if uid == "" && had[user] && state.Failures[user].Reason == "" {
			state.Failures[user] = domain.KubernetesAccessFailure{Reason: domain.KubernetesAccessUnreachable}
		}
	}
	if err != nil && readonly.On() {
		var left []string
		for _, user := range slices.Sorted(maps.Keys(known)) {
			if known[user] == "" && !slices.Contains(state.Removed, user) {
				left = append(left, user)
			}
		}
		if len(left) > 0 {
			err = fmt.Errorf("may still have access: %s: %w", strings.Join(left, ", "), err)
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.states[id] = a.states[id].next(state, err, a.now())
	return err
}

// next is what is known after another look, which may have failed in part.
func (before lookedAt) next(state domain.KubernetesAccessState, err error, now time.Time) lookedAt {
	after := lookedAt{KubernetesAccessState: state, reopened: before.reopened, strays: map[string]time.Time{}}
	restored := domain.KubernetesAccessFailure{Reason: domain.KubernetesAccessRestored}
	if state.AdminWasOpen && before.AdminClosed || state.Failures[""] == restored || !after.reopened.IsZero() && (state.AdminWasOpen || !state.AdminClosed) {
		after.reopened = now
	}
	if state.Failures[""].Reason == "" && !after.reopened.IsZero() && now.Sub(after.reopened) < accessWarningTime {
		state.Failures[""] = restored
	}
	if err != nil {
		// A cluster that does not answer changes nothing about what is known of it.
		if failure, ok := before.Failures[""]; ok && !state.AdminClosed && state.Failures[""].Reason == "" {
			state.Failures[""] = failure
		}
		after.AdminClosed = state.AdminClosed || before.AdminClosed
		if state.OthersUnknown && len(state.Others) == 0 {
			after.Others = before.Others
		}
	}
	for name, at := range before.strays {
		if now.Sub(at) < accessWarningTime {
			after.strays[name] = at
		}
	}
	for _, name := range state.Strays {
		if _, there := after.strays[name]; there || len(after.strays) < accessStraysShown {
			after.strays[name] = now
		}
	}
	return after
}

// hasToGo says whether somebody may still have an account that has to go. One that is only being made is none.
func hasToGo(a domain.KubernetesAccess) bool {
	return !a.Allowed || a.AccountUID == "" && !a.ExpiresAt.IsZero()
}

// setAccess says who can use a cluster. It is left out when that cannot be read.
func (s kubernetesRoutes) setAccess(r *http.Request, k *domain.KubernetesCluster) {
	ctx, cancel := context.WithTimeout(r.Context(), statusReadTimeout)
	defer cancel()
	rows, err := s.k.Store.ListKubernetesAccess(ctx, k.ID)
	if err != nil {
		log.Printf("read access to %s: %v", k.ID, err)
		return
	}
	a := s.sync.access
	a.mu.Lock()
	state, looked := a.states[k.ID]
	a.mu.Unlock()
	out := domain.KubernetesClusterAccess{Stuck: []domain.KubernetesStuckAccess{}, Admins: append([]domain.KubernetesAdminGrant{}, state.Others...),
		AdminsUnknown: !looked || state.OthersUnknown, Unchecked: looked && state.AccountsUnknown, Removed: slices.AppendSeq([]string{}, maps.Keys(state.strays))}
	slices.Sort(out.Removed)
	user, _ := CurrentUser(r.Context())
	names := map[string]string{}
	for _, row := range rows {
		names[row.UserID] = row.DisplayName
		if row.UserID == user.ID && row.Allowed && row.AccountUID != "" {
			out.Mine = &domain.KubernetesOwnAccess{ExpiresAt: row.ExpiresAt}
		}
		if _, failed := state.Failures[row.UserID]; !failed && hasToGo(row) {
			out.Stuck = append(out.Stuck, domain.KubernetesStuckAccess{UserID: row.UserID, DisplayName: row.DisplayName,
				KubernetesAccessFailure: domain.KubernetesAccessFailure{Reason: domain.KubernetesAccessPending}})
		}
	}
	for _, id := range slices.Sorted(maps.Keys(state.Failures)) {
		out.Stuck = append(out.Stuck, domain.KubernetesStuckAccess{UserID: id, DisplayName: names[id], KubernetesAccessFailure: state.Failures[id]})
	}
	k.Access = &out
}

// kubeconfig makes a kubeconfig for who asks. The log says that, and never what is in it. Nothing keeps it.
func (s kubernetesRoutes) kubeconfig(w http.ResponseWriter, r *http.Request) {
	user, ok := CurrentUser(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "LOGIN_REQUIRED", "log in first")
		return
	}
	var body struct {
		// Renew ends all that the user got before.
		Renew bool `json:"renew"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "INVALID_JSON", errInvalidJSON.Error())
		return
	}
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if k.Deleting {
		kubernetesError("", storepkg.ErrKubernetesDeleting).write(w)
		return
	}
	// Not with the request's: half an account would be left when the browser goes.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), changeTimeout)
	defer cancel()
	made, apiErr := s.issue(ctx, k.ID, user.ID, body.Renew)
	if apiErr != nil {
		s.sync.access.wake() // to clear up what was begun
		apiErr.write(w)
		return
	}
	log.Printf("a kubeconfig of kubernetes cluster %s was made for %s", k.ID, user.ID)
	w.Header().Set("Content-Type", "application/yaml")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s.yaml"`, k.Name))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(made.Content)
}

func (s kubernetesRoutes) issue(ctx context.Context, id, userID string, renew bool) (domain.KubernetesKubeconfig, *apiError) {
	none := domain.KubernetesKubeconfig{}
	unlock, err := s.sync.access.lock(ctx, id)
	if err != nil {
		return none, errKubernetesAccess
	}
	defer unlock()
	// own returns the user's row, or nil when they may not use the project any more.
	own := func() (*domain.KubernetesAccess, *apiError) {
		rows, err := s.k.Store.ListKubernetesAccess(ctx, id)
		if err != nil {
			return nil, kubernetesError("read access to "+id, err)
		}
		i := slices.IndexFunc(rows, func(a domain.KubernetesAccess) bool { return a.UserID == userID && a.Allowed })
		if i < 0 {
			return nil, kubernetesError("", storepkg.ErrNotFound)
		}
		return &rows[i], nil
	}
	if err := s.k.Store.StartKubernetesAccess(ctx, id, userID); err != nil {
		return none, kubernetesError("record access to "+id, err)
	}
	row, apiErr := own()
	if apiErr != nil {
		return none, apiErr
	}
	keep := row.AccountUID
	if renew {
		keep = ""
	}
	made, err := s.k.ControlPlanes.IssueKubeconfig(ctx, id, userID, keep)
	if err != nil {
		return none, issueError(id, err)
	}
	err = s.k.Store.SetKubernetesAccess(ctx, id, userID, row.AccountUID, made.AccountUID, made.ExpiresAt)
	if errors.Is(err, storepkg.ErrNotFound) {
		return none, errKubernetesAccess // all kubeconfigs were ended meanwhile
	}
	if err != nil {
		return none, kubernetesError("record access to "+id, err)
	}
	// Who lost the project meanwhile gets nothing, and the account goes with the next look.
	if _, apiErr := own(); apiErr != nil {
		return none, apiErr
	}
	return made, nil
}

var errKubernetesAccess = &apiError{http.StatusBadGateway, "KUBERNETES_ACCESS_FAILED", "the cluster did not make a kubeconfig; try again shortly"}

func issueError(id string, err error) *apiError {
	if errors.Is(err, kubevirt.ErrNoKubeconfig) {
		return &apiError{http.StatusConflict, "KUBERNETES_NOT_RUNNING", err.Error()}
	}
	log.Printf("make a kubeconfig of %s: %v", id, tenantError(err))
	if errors.Is(err, kubevirt.ErrAccessLeaving) {
		return &apiError{http.StatusConflict, "KUBERNETES_ACCESS_LEAVING", err.Error()}
	}
	if strings.Contains(err.Error(), "database space exceeded") {
		return errKubernetesFull
	}
	return errKubernetesAccess
}

// resetKubeconfigs ends every kubeconfig of a cluster; each member has to get a new one. It only says so in the database,
// as a cluster can take long to answer. Its page tells which still work.
func (s kubernetesRoutes) resetKubeconfigs(w http.ResponseWriter, r *http.Request) {
	if user, ok := CurrentUser(r.Context()); !ok || !user.IsAdmin() {
		writeError(w, http.StatusForbidden, "ADMIN_REQUIRED", "only admins may do this")
		return
	}
	k, apiErr := s.read(r)
	if apiErr != nil {
		apiErr.write(w)
		return
	}
	if err := s.k.Store.ResetKubernetesAccess(r.Context(), k.ID); err != nil {
		kubernetesError("reset access to "+k.ID, err).write(w)
		return
	}
	s.sync.access.wake()
	w.WriteHeader(http.StatusAccepted)
}
