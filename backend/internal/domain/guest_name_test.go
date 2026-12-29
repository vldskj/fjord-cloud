package domain

import (
	"strings"
	"testing"
)

// A guest is named after the part of its VM's ID before a dot, cut to 63 characters, unless it kept a name.
func TestAGuestsName(t *testing.T) {
	long := strings.Repeat("a", 70)
	for _, c := range []struct {
		vm   VirtualMachine
		want string
	}{
		{VirtualMachine{ID: "platform-db"}, "platform-db"},
		{VirtualMachine{ID: long}, long[:63]},
		{VirtualMachine{ID: "platform-db.x"}, "platform-db"},
		{VirtualMachine{ID: "platform-db2", GuestHostname: "platform-db"}, "platform-db"},
	} {
		if got := c.vm.GuestName(); got != c.want {
			t.Fatalf("%+v: %q", c.vm, got)
		}
	}
}
