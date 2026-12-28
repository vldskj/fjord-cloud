package domain

import "testing"

func TestIgnoresCloudInit(t *testing.T) {
	for _, test := range []struct {
		kind, url, name string
		want            bool
	}{
		{ImageSourceURL, "https://download.cirros-cloud.net/0.6.2/cirros-0.6.2-x86_64-disk.img", "", true},
		{ImageSourceURL, "https://mirror/a/CirrOS-0.5.img?x=/ubuntu.img", "", true},
		{ImageSourceUpload, "", "cirros-0.6.2-x86_64-disk.img", true},
		// Ubuntu, in a folder or of a VM that is called so.
		{ImageSourceURL, "https://mirror/cirros-mirror/ubuntu.img", "", false},
		{ImageSourceURL, "https://mirror/ubuntu.img?from=/cirros-0.6.img", "", false},
		{ImageSourceUpload, "", "ubuntu-not-cirros-24.img", false},
		{ImageSourceSnapshot, "", "base (cirros-lookalike)", false},
		{ImageSourceSnapshot, "", "cirros-base (web)", false},
		{ImageSourceURL, "", "", false},
	} {
		image := Image{Name: "cirros-of-mine", SourceKind: test.kind, SourceURL: test.url, SourceName: test.name}
		if got := image.IgnoresCloudInit(); got != test.want {
			t.Errorf("%+v: %v", test, got)
		}
	}
}
