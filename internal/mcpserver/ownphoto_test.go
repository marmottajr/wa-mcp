package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

// The own profile is only reachable through the known tools: every one needs the scope `profile` and none accepts a target.
func TestOwnProfileToolsAreScopedAndTargetless(t *testing.T) {
	known := map[string]bool{"get_profile_picture": true, "group_set_photo": true, "group_remove_photo": true,
		"set_profile_photo": true, "set_profile_name": true, "set_profile_status": true}
	params := map[string]string{"set_profile_photo": "dry_run source", "set_profile_name": "dry_run name", "set_profile_status": "dry_run text"}
	for _, on := range []bool{false, true} {
		e := newAlEnv(t, on)
		seen := 0
		for _, n := range e.toolNames() {
			if known[n] {
				seen++
			} else if strings.Contains(n, "photo") || strings.Contains(n, "picture") || strings.Contains(n, "profile") {
				t.Errorf("unexpected tool %s", n)
			}
		}
		if seen != len(known) {
			t.Errorf("allowlist=%v: only %d of the known tools listed", on, seen)
		}
		l, err := e.sess.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, x := range l.Tools {
			want, ok := params[x.Name]
			if !ok {
				continue
			}
			var in struct {
				Properties map[string]any `json:"properties"`
			}
			b, _ := json.Marshal(x.InputSchema)
			_ = json.Unmarshal(b, &in)
			for p := range in.Properties {
				if !strings.Contains(" "+want+" ", " "+p+" ") {
					t.Errorf("%s: unexpected parameter %s", x.Name, p)
				}
			}
			if out, _ := json.Marshal(x.OutputSchema); strings.Contains(string(out)+x.Description, "approval_required") {
				t.Errorf("%s advertises an approval it never asks for", x.Name)
			}
		}
		// the usual full key, without `profile`: refused
		s := e.connect("read media send admin_read groups")
		for n := range params {
			if _, code := e.callAs(s, n, guardArgs()[n]); code != "forbidden" {
				t.Errorf("%s without the scope: %q", n, code)
			}
			if _, code := e.callAs(s, n, map[string]any{"jid": alFriend}); code == "" {
				t.Errorf("%s accepted a target", n)
			}
		}
		if e.fw.count() != 0 {
			t.Fatalf("reached WhatsApp: %v", e.fw.effects)
		}
	}
}
