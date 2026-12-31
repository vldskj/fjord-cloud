package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/vldskj/fjord-cloud/backend/internal/domain"
)

// Of a public image a member gets the server and the path of the address. An admin, and a project of its own image,
// get the address as it was given.
func TestMembersGetServerAndPathOfAPublicImagesAddress(t *testing.T) {
	const whole = "https://reader:word@images.example.com:8443/a%2Fb/noble.img?part=1&key=2#top"
	for _, test := range []struct{ scope, address, member string }{
		{"public", whole, "https://images.example.com:8443/a%2Fb/noble.img"},
		{"public", "http://images.example.com/noble.img", "http://images.example.com/noble.img"},
		{"public", "https://images.example.com?key=2", "https://images.example.com"},
		{"public", "https://images.example.com/%zz?key=2", ""},
		{"public", "https://reader:wo/rd@images.example.com/noble.img", ""},
		{"public", "noble.img?key=2", ""},
		{"public", "", ""},
		{"project", whole, whole},
		{"", whole, "https://images.example.com:8443/a%2Fb/noble.img"}, // of whom it is not said
	} {
		image := domain.Image{ID: "i", Scope: test.scope, SourceURL: test.address}
		for name, value := range map[string]any{"one": image, "list": []domain.Image{image}, "inside": map[string]any{"image": image}} {
			address := func(member bool) string {
				rec := httptest.NewRecorder()
				w := http.ResponseWriter(rec)
				if member {
					w = &memberWriter{ResponseWriter: rec}
				}
				writeJSON(w, http.StatusOK, map[string]any{"data": value})
				var got struct{ Data any }
				if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if items, ok := got.Data.([]any); ok {
					got.Data = items[0]
				}
				fields := got.Data.(map[string]any)
				if inside, ok := fields["image"].(map[string]any); ok {
					fields = inside
				}
				return fields["sourceUrl"].(string)
			}
			if got := address(true); got != test.member {
				t.Errorf("%s image %q, %s: a member gets %q, want %q", test.scope, test.address, name, got, test.member)
			}
			if got := address(false); got != test.address {
				t.Errorf("%s image %q, %s: an admin gets %q", test.scope, test.address, name, got)
			}
		}
	}
}

// The routes a member has: the list, which picking an image for a VM reads too, and registering an own image.
func TestImageRoutesAnswerMembersWithTheShortAddress(t *testing.T) {
	const whole = "https://reader:word@images.example.com/noble.img?key=2"
	store := &fakeCatalogStore{images: []domain.Image{

		// The store lists public images in every project; this one does by the project.
		{ID: "public", ProjectID: "data", Scope: "public", SourceURL: whole}, {ID: "own", ProjectID: "data", Scope: "project", SourceURL: whole}}}
	router := NewRouter("test", store)
	send := func(method, body string) []byte {
		rec := httptest.NewRecorder()
		router.ServeHTTP(&memberWriter{ResponseWriter: rec}, httptest.NewRequest(method, "/api/v1/projects/data/images", bytes.NewBufferString(body)))
		if rec.Code >= 300 {
			t.Fatalf("%s: %d %s", method, rec.Code, rec.Body)
		}
		return rec.Body.Bytes()
	}
	var list struct{ Data []domain.Image }
	if err := json.Unmarshal(send(http.MethodGet, ""), &list); err != nil || len(list.Data) != 2 {
		t.Fatalf("%v %+v", err, list)
	}
	if got := list.Data[0].SourceURL; got != "https://images.example.com/noble.img" {
		t.Errorf("the public image: %q", got)
	}
	if got := list.Data[1].SourceURL; got != whole {
		t.Errorf("the own image: %q", got)
	}
	var made struct{ Data domain.Image }
	if err := json.Unmarshal(send(http.MethodPost, `{"name":"new","osType":"linux","sourceUrl":"`+whole+`"}`), &made); err != nil || made.Data.SourceURL != whole {
		t.Errorf("registering an own image: %v %q", err, made.Data.SourceURL)
	}
	if store.images[0].SourceURL != whole {
		t.Errorf("the address that is kept changed: %q", store.images[0].SourceURL)
	}
}

// The cluster's words name the address it fetches from as a whole.
func TestMembersGetServerAndPathInTheClustersWords(t *testing.T) {
	for words, want := range map[string]string{
		`Unable to connect: Get "https://reader:***@images.example.com/noble.img?key=a'b,c": EOF`: `Unable to connect: Get "https://images.example.com/noble.img": EOF`,
		`fetching 'HTTPS://images.example.com/noble.img?key=2', then stopped`:                     `fetching 'https://images.example.com/noble.img', then stopped`,
		`see https://images.example.com/noble.img?key=2.`:                                         `see https://images.example.com/noble.img.`,
		`wrote \"https://images.example.com/a?key=2\" down`:                                       `wrote \"https://images.example.com/a\" down`,
		`bad https://images.example.com/%zz?key=2 there`:                                          `bad an address there`,
		`dial http://[2001:db8::1]: refused, not http://10.1.2.3/a?key=2`:                         `dial http://[2001:db8::1]: refused, not http://an internal address/a`,
		`pulled docker.io/library/nginx:1.29 from https://registry.example.com/v2/`:               `pulled docker.io/library/nginx:1.29 from https://registry.example.com/v2/`,
	} {
		rec := httptest.NewRecorder()
		writeJSON(&memberWriter{ResponseWriter: rec}, http.StatusOK, map[string]any{"data": domain.VirtualMachineDetail{FailureMessage: words}})
		var got struct{ Data domain.VirtualMachineDetail }
		if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if got.Data.FailureMessage != want {
			t.Errorf("%s\n got %s\nwant %s", words, got.Data.FailureMessage, want)
		}
	}
}
