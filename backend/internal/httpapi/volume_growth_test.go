package httpapi

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	"github.com/vldskj/fjord-cloud/backend/internal/kubevirt"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

func (s *fakeCatalogStore) GrowVolume(_ context.Context, projectID string, id string, sizeBytes int64) (domain.Volume, error) {
	i := s.findVolume(projectID, id)
	if i < 0 {
		return domain.Volume{}, storepkg.ErrVolumeNotFound
	}
	switch {
	case s.quotaErr != nil:
		return domain.Volume{}, s.quotaErr
	case s.volumes[i].RevertingTo != "":
		return domain.Volume{}, storepkg.ErrVolumeReverting
	case sizeBytes <= s.volumes[i].SizeBytes:
		return domain.Volume{}, storepkg.ErrVolumeNotLarger
	}
	s.volumes[i].SizeBytes = sizeBytes
	return s.volumes[i], nil
}

func (s *fakeCatalogStore) ListAllVolumes(context.Context) ([]domain.Volume, error) {
	return append([]domain.Volume{}, s.volumes...), nil
}

func (p *recordingProvisioner) GrowVolumeDisks(_ context.Context, volumes []domain.Volume) error {
	for _, v := range volumes {
		p.grown = append(p.grown, v)
	}
	return p.growErr
}

// fakeGrowth says whether disks may grow.
type fakeGrowth bool

func (f fakeGrowth) VolumeGrowthSupported(context.Context) (bool, error) { return bool(f), nil }

func newGrowthEnv(supported bool) (*volumeEnv, string) {
	e := newVolumeEnv()
	e.store.volumes = []domain.Volume{{ID: "platform-data", ProjectID: "platform", Name: "data", SizeBytes: 20 << 30}}
	e.states["platform-data"] = kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}
	e.router = NewRouterWithDependencies(Dependencies{Version: "test", Store: e.store, Provisioner: e.prov, VolumeStateReader: e.states,
		VolumeGrowth: fakeGrowth(supported)})
	return e, "/volumes/platform-data/grow"
}

// A volume grows when the storage class lets disks grow: the database takes the size, then the cluster is asked for
// it. A cluster that does not answer leaves the volume grown in the database, for the loop to ask again.
func TestGrowVolume(t *testing.T) {
	e, grow := newGrowthEnv(true)
	if code, body := e.do(t, http.MethodPost, grow, `{"sizeGiB":40}`); code != http.StatusAccepted || body["data"].(map[string]any)["sizeBytes"] != float64(40<<30) {
		t.Fatalf("grow: %d %v", code, body)
	}
	if e.store.volumes[0].SizeBytes != 40<<30 || len(e.prov.grown) != 1 || e.prov.grown[0].SizeBytes != 40<<30 {
		t.Fatalf("store %d, cluster asked %v", e.store.volumes[0].SizeBytes, e.prov.grown)
	}
	e.states["platform-data"] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse}
	e.prov.growErr = errors.New("cluster down")
	if code, body := e.do(t, http.MethodPost, grow, `{"sizeGiB":50}`); code != http.StatusAccepted || e.store.volumes[0].SizeBytes != 50<<30 {
		t.Fatalf("grow while the cluster fails: %d %v", code, body)
	}
}

// What cannot grow is refused before anything changes.
func TestGrowVolumeRefusals(t *testing.T) {
	cases := []struct {
		name      string
		supported bool
		state     kubevirt.VolumeState
		body      string
		code      int
		errCode   string
	}{
		{"storage class does not let disks grow", false, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_GROWTH_UNAVAILABLE"},
		{"not larger", true, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}, `{"sizeGiB":20}`, http.StatusBadRequest, "VOLUME_SIZE_NOT_LARGER"},
		{"too large", true, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}, `{"sizeGiB":2000}`, http.StatusBadRequest, "VOLUME_SIZE_OUT_OF_RANGE"},
		{"no size", true, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable}, `{}`, http.StatusBadRequest, "VOLUME_SIZE_NOT_LARGER"},
		{"still growing", true, kubevirt.VolumeState{Status: kubevirt.VolumeAvailable, Growing: true}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_GROWING"},
		{"being made", true, kubevirt.VolumeState{Status: kubevirt.VolumeCreating}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_NOT_GROWABLE"},
		{"being reverted", true, kubevirt.VolumeState{Status: kubevirt.VolumeReverting}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_NOT_GROWABLE"},
		{"detaching", true, kubevirt.VolumeState{Status: kubevirt.VolumeDetaching}, `{"sizeGiB":40}`, http.StatusConflict, "VOLUME_NOT_GROWABLE"},
	}
	for _, c := range cases {
		e, grow := newGrowthEnv(c.supported)
		e.states["platform-data"] = c.state
		if code, body := e.do(t, http.MethodPost, grow, c.body); code != c.code || errCode(body) != c.errCode {
			t.Errorf("%s: %d %v", c.name, code, body)
		}
		if e.store.volumes[0].SizeBytes != 20<<30 || len(e.prov.grown) != 0 {
			t.Errorf("%s: grew to %d, asked %v", c.name, e.store.volumes[0].SizeBytes, e.prov.grown)
		}
	}
	e, grow := newGrowthEnv(true)
	e.store.quotaErr = &storepkg.QuotaError{Exceeded: []domain.QuotaExcess{{Resource: "diskBytes", Requested: 20 << 30, Limit: 30 << 30}}}
	if code, body := e.do(t, http.MethodPost, grow, `{"sizeGiB":40}`); code != http.StatusConflict || errCode(body) != "QUOTA_EXCEEDED" || len(e.prov.grown) != 0 {
		t.Fatalf("over the limit: %d %v", code, body)
	}
}

// A growing volume says so, with what the cluster says against it.
func TestAGrowingVolumeSaysSo(t *testing.T) {
	e, _ := newGrowthEnv(true)
	e.states["platform-data"] = kubevirt.VolumeState{Status: kubevirt.VolumeInUse, Growing: true, GrowMessage: "no room"}
	code, body := e.do(t, http.MethodGet, "/volumes/platform-data", "")
	v := body["data"].(map[string]any)
	if code != http.StatusOK || v["growing"] != true || v["growMessage"] != "no room" || v["status"] != "InUse" {
		t.Fatalf("%d %v", code, body)
	}
}

// The loop asks the cluster again for every volume's size, for a grow whose request failed or never went out.
func TestVolumeGrowSyncAsksForEverySize(t *testing.T) {
	store := &fakeCatalogStore{volumes: []domain.Volume{{ID: "a", SizeBytes: 1 << 30}, {ID: "b", SizeBytes: 2 << 30}}}
	prov := &recordingProvisioner{}
	NewVolumeGrowSync(store, prov).round(context.Background())
	if len(prov.grown) != 2 || prov.grown[1].SizeBytes != 2<<30 {
		t.Fatalf("asked %v", prov.grown)
	}
}
