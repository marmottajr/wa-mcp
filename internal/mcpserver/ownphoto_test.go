package mcpserver

import (
	"strings"
	"testing"
)

// The own profile photo is only reachable through the local CLI (internal/ownphoto): with every scope, the only
// photo tools are the known ones.
func TestNoOwnProfilePhotoTool(t *testing.T) {
	known := map[string]bool{"get_profile_picture": true, "group_set_photo": true, "group_remove_photo": true}
	for _, on := range []bool{false, true} {
		e := newAlEnv(t, on)
		e.sess = e.connect("read media send admin_read groups")
		seen := 0
		for _, n := range e.toolNames() {
			if known[n] {
				seen++
			} else if strings.Contains(n, "photo") || strings.Contains(n, "picture") || strings.Contains(n, "profile") {
				t.Errorf("unexpected tool %s", n)
			}
		}
		if seen != len(known) {
			t.Errorf("allowlist=%v: only %d of the known photo tools listed", on, seen)
		}
	}
}
