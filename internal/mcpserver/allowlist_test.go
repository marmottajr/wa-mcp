package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/contract"
	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/profilepic"
	"wa-mcp/internal/send"
	"wa-mcp/internal/signedurl"
	"wa-mcp/internal/state"
	"wa-mcp/internal/store/sqlite"
	"wa-mcp/internal/wa"
)

// Fictional numbers only.
const (
	alOwn    = "15550000001@s.whatsapp.net"
	alOwnLID = "900000000000001@lid"
	alFriend = "15550000002@s.whatsapp.net"
	alMember = "15550000003@s.whatsapp.net"
	alAdmin  = "15550000004@s.whatsapp.net"
	alNew    = "15550000005@s.whatsapp.net"
	alGroup  = "120363000000000001@g.us"
	allScope = "read media send groups admin_read profile"
)

// alWA records everything that would be visible to third parties.
type alWA struct {
	mu      sync.Mutex
	n       int
	effects []string
	sent    []wa.OutMessage

	profileErr error // answer of WhatsApp to the own-profile calls
}

func (f *alWA) hit(s string) { f.mu.Lock(); f.effects = append(f.effects, s); f.mu.Unlock() }
func (f *alWA) count() int   { f.mu.Lock(); defer f.mu.Unlock(); return len(f.effects) }
func (f *alWA) lastMsg() wa.OutMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sent[len(f.sent)-1]
}

func (f *alWA) NewMessageID() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.n++
	return fmt.Sprintf("OUT%05d", f.n)
}
func (f *alWA) Send(_ context.Context, m wa.OutMessage) (wa.SentMessage, error) {
	f.hit("send:" + m.Kind + ":" + m.ChatJID)
	f.mu.Lock()
	f.sent = append(f.sent, m)
	f.mu.Unlock()
	return wa.SentMessage{ID: m.ID, TS: time.Now(), ChatJID: m.ChatJID}, nil
}
func (f *alWA) MarkRead(context.Context, string, string, []string, time.Time) error {
	f.hit("read")
	return nil
}
func (f *alWA) ResolvePhone(_ context.Context, p string) (string, bool, error) {
	return p[1:] + "@s.whatsapp.net", true, nil
}
func (f *alWA) IsConnected() bool         { return true }
func (f *alWA) OwnJIDs() (string, string) { return alOwn, alOwnLID }
func (f *alWA) GroupState(_ context.Context, jid string) (*wa.GroupState, error) {
	return &wa.GroupState{JID: jid, Name: "Example Group", Participants: []wa.GroupMember{{JID: alOwn, IsAdmin: true}, {JID: alMember}, {JID: alAdmin, IsAdmin: true}}}, nil
}
func (f *alWA) UpdateGroupParticipants(_ context.Context, _ string, ps []string, action string) ([]wa.GroupParticipantResult, error) {
	f.hit("group:" + action + ":" + strings.Join(ps, ","))
	var out []wa.GroupParticipantResult
	for _, p := range ps {
		out = append(out, wa.GroupParticipantResult{JID: p})
	}
	return out, nil
}
func (f *alWA) GroupInviteLink(context.Context, string, bool) (string, error) {
	f.hit("group:invite")
	return "https://chat.whatsapp.com/ExampleInvite", nil
}
func (f *alWA) CreateGroup(_ context.Context, name string, ps []string) (*wa.GroupState, []wa.GroupParticipantResult, error) {
	f.hit("group:create")
	return &wa.GroupState{JID: "120363000000000099@g.us", Name: name}, nil, nil
}
func (f *alWA) SetGroupName(context.Context, string, string) error {
	f.hit("group:name")
	return nil
}
func (f *alWA) SetGroupTopic(context.Context, string, string) error {
	f.hit("group:topic")
	return nil
}
func (f *alWA) SetGroupPhoto(context.Context, string, []byte) (string, error) {
	f.hit("group:photo")
	return "1", nil
}
func (f *alWA) GetProfilePicture(context.Context, string, bool) (*wa.ProfilePictureInfo, error) {
	return nil, wa.ErrProfilePicNotSet
}

func (f *alWA) SetOwnProfilePhoto(_ context.Context, jpeg []byte) (string, error) {
	f.hit(fmt.Sprintf("profile:photo:%t", bytes.HasPrefix(jpeg, []byte{0xFF, 0xD8, 0xFF})))
	return "1700000001", f.profileErr
}
func (f *alWA) SetOwnPushName(_ context.Context, name string) (bool, error) {
	f.hit("profile:name:" + name)
	return true, f.profileErr
}
func (f *alWA) SetOwnStatusMessage(_ context.Context, text string) error {
	f.hit("profile:status:" + text)
	return f.profileErr
}

type alEnv struct {
	t    *testing.T
	d    *Deps
	fw   *alWA
	url  string
	dir  string
	sess *mcp.ClientSession
}

func newAlEnv(t *testing.T, enabled bool) *alEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	for _, q := range []string{
		`INSERT INTO jids(jid,kind,first_seen_ts,last_seen_ts) VALUES('` + alOwn + `','pn',0,0),('` + alFriend + `','pn',0,0),('` + alMember + `','pn',0,0),('` + alAdmin + `','pn',0,0),('` + alGroup + `','group',0,0)`,
		`INSERT INTO chats(id,jid,type,name,updated_ts) VALUES(1,'` + alFriend + `','dm',NULL,0),(2,'` + alGroup + `','group','Example Group',0)`,
		`INSERT INTO chat_participants(chat_id,jid,role) VALUES(2,'` + alOwn + `','admin'),(2,'` + alMember + `','member'),(2,'` + alAdmin + `','admin')`,
		fmt.Sprintf(`INSERT INTO messages(id,chat_id,wa_message_id,sender_jid,from_me,ts,type,text,current_text,source,created_ts,updated_ts) VALUES
			(1,1,'IN1','%s',0,%d,'text','incoming','incoming','live',0,0),(2,1,'MINE1','%s',1,%d,'text','mine','mine','live',0,0),(3,2,'GIN1','%s',0,%d,'text','third-party words','third-party words','live',0,0)`,
			alFriend, now-3000, alOwn, now-2000, alMember, now-1000),
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	fw := &alWA{}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	ks := &killswitch.KS{DB: db}
	st := state.New("test")
	st.SetState("online")
	allow := &allowlist.Engine{DB: db, Enabled: enabled, TTL: 24 * time.Hour, Own: fw.OwnJIDs}
	L := send.DefaultLimits()
	L.PerChatPerMin, L.PerChatPerHour, L.GlobalPerHour, L.GlobalPerDay = 500, 500, 500, 500
	svc := &send.Service{DB: db, KS: ks, Client: fw, Log: log, Allow: allow, ApprovalDir: dir,
		Cfg: send.Config{Enabled: true, Limits: L, ExemptSelf: true, AllowMarkRead: true}, Sleep: func(context.Context, time.Duration) error { return nil }}
	// stand-ins for ffmpeg/ffprobe: the voice tool has to get past conversion to reach the check
	script := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	conv := &send.Converter{
		FFmpeg:  script("ffmpeg", `for a; do last=$a; done; if [ "$last" = out.ogg ]; then cp in.bin out.ogg; else printf 'aabbccdd'; fi`),
		FFprobe: script("ffprobe", `echo '{"streams":[{"codec_name":"opus","channels":1,"sample_rate":"48000"}],"format":{"duration":"2.0"}}'`),
	}
	d := &Deps{DB: db, State: st, KS: ks, Log: log, SendEnabled: true, Allow: allow,
		ProfilePic: &profilepic.Service{Client: fw, Log: log},
		Backfill:   func(context.Context, string, int) (string, string) { return "m_1", "" },
		Send: &SendDeps{Svc: svc, Conv: conv, Fetch: &send.Fetcher{}, Signer: &signedurl.Signer{Key: []byte(strings.Repeat("k", 32))}, PublicBaseURL: "https://wa.example.com",
			MaxUpload: 64 << 20, InlineMaxUpload: 2 << 20, OwnJIDs: fw.OwnJIDs, CASPath: func(string) string { return "" },
			Groups:  &send.GroupService{Svc: svc, Client: fw, Cfg: send.GroupConfig{Enabled: true, Limits: send.GroupLimits{MaxPerCall: 20}}},
			Profile: &send.ProfileService{Svc: svc, Client: fw}}}
	e := &alEnv{t: t, d: d, fw: fw, dir: dir}
	withTTS(e)
	srv := New(d)
	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	// the bearer token is simply the list of scopes
	auth := mcpauth.RequireBearerToken(func(_ context.Context, tok string, _ *http.Request) (*mcpauth.TokenInfo, error) {
		return TokenInfo("k_test", strings.Split(tok, "+"), "203.0.113.1", time.Time{}), nil
	}, &mcpauth.RequireBearerTokenOptions{AllowMissingExpiration: true})
	ts := httptest.NewServer(auth(h))
	t.Cleanup(ts.Close)
	e.url = ts.URL
	e.sess = e.connect(allScope)
	return e
}

type bearer string

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+string(b))
	return http.DefaultTransport.RoundTrip(r)
}

func (e *alEnv) connect(scopes string) *mcp.ClientSession {
	e.t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	s, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: e.url, HTTPClient: &http.Client{Transport: bearer(strings.ReplaceAll(scopes, " ", "+"))}}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { s.Close() })
	return s
}

func (e *alEnv) callAs(s *mcp.ClientSession, name string, args map[string]any) (map[string]any, string) {
	e.t.Helper()
	res, err := s.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		e.t.Fatalf("%s: %v", name, err)
	}
	b, _ := json.Marshal(res.StructuredContent)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if res.IsError {
		c, _ := m["code"].(string)
		if c == "" {
			c = "sdk_error:" + res.Content[0].(*mcp.TextContent).Text
		}
		return m, c
	}
	return m, ""
}

func (e *alEnv) call(name string, args map[string]any) (map[string]any, string) {
	e.t.Helper()
	return e.callAs(e.sess, name, args)
}

func (e *alEnv) ok(name string, args map[string]any) map[string]any {
	e.t.Helper()
	m, code := e.call(name, args)
	if code != "" {
		e.t.Fatalf("%s: unexpected error %s: %v", name, code, m)
	}
	return m
}

func (e *alEnv) fails(want, name string, args map[string]any) {
	e.t.Helper()
	if m, code := e.call(name, args); code != want {
		e.t.Fatalf("%s: want %q, got %q: %v", name, want, code, m)
	}
}

// staged calls a write tool and expects a pending approval, with nothing sent.
func (e *alEnv) staged(name string, args map[string]any) string {
	e.t.Helper()
	before := e.fw.count()
	m := e.ok(name, args)
	id, _ := m["approval_id"].(string)
	if m["approval_required"] != true || id == "" || m["allowlist_level"] != "read" || m["summary"] == "" || m["expires_at"] == nil {
		e.t.Fatalf("%s: not a pending approval: %v", name, m)
	}
	if e.fw.count() != before {
		e.t.Fatalf("%s: reached WhatsApp before approval: %v", name, e.fw.effects)
	}
	return id
}

func (e *alEnv) allow(level allowlist.Level, jids ...string) {
	e.t.Helper()
	for _, j := range jids {
		if _, err := allowlist.Add(context.Background(), e.d.DB, j, level, ""); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *alEnv) str(q string, args ...any) string {
	e.t.Helper()
	var s any
	if err := e.d.DB.QueryRow(q, args...).Scan(&s); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return fmt.Sprint(s)
}

func (e *alEnv) toolNames() []string {
	e.t.Helper()
	l, err := e.sess.ListTools(context.Background(), nil)
	if err != nil {
		e.t.Fatal(err)
	}
	var out []string
	for _, x := range l.Tools {
		out = append(out, x.Name)
	}
	sort.Strings(out)
	return out
}

func testJPEG() []byte {
	var b bytes.Buffer
	_ = jpeg.Encode(&b, image.NewRGBA(image.Rect(0, 0, 80, 80)), nil)
	return b.Bytes()
}

// guardArgs: one valid call per tool that is visible to third parties. A new write tool must be added here.
func guardArgs() map[string]map[string]any {
	img := base64.StdEncoding.EncodeToString(testJPEG())
	g := map[string]any{"group_jid": alGroup}
	with := func(kv ...any) map[string]any {
		m := map[string]any{"group_jid": g["group_jid"]}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i].(string)] = kv[i+1]
		}
		return m
	}
	return map[string]map[string]any{
		"send_text":                 {"to": alFriend, "text": "hello"},
		"reply_to_message":          {"quoted": map[string]any{"ref": "m_1"}, "text": "hello back"},
		"react_to_message":          {"ref": "m_1", "emoji": "👍"},
		"edit_message":              {"ref": "m_2", "text": "edited"},
		"send_media":                {"to": alFriend, "kind": "image", "caption": "a caption", "source": map[string]any{"base64": img, "mime": "image/jpeg"}},
		"send_voice_note_audio":     {"to": alFriend, "source": map[string]any{"base64": base64.StdEncoding.EncodeToString([]byte("OggS-example")), "mime": "audio/ogg"}},
		"send_voice_note_tts":       {"to": alFriend, "texto": "hello"},
		"mark_as_read":              {"chat_jid": alFriend},
		"group_add_participants":    with("participants", []string{alNew}),
		"group_remove_participants": with("participants", []string{alMember}),
		"group_promote_admins":      with("participants", []string{alMember}),
		"group_demote_admins":       with("participants", []string{alAdmin}),
		"group_get_invite_link":     with(),
		"group_reset_invite_link":   with(),
		"group_create":              {"name": "New Group", "participants": []string{alNew}},
		"group_set_name":            with("name", "Other name"),
		"group_set_description":     with("description", "Other description"),
		"group_set_photo":           with("image_base64", img, "mime", "image/jpeg"),
		"group_remove_photo":        with(),
		"set_profile_photo":         {"source": map[string]any{"base64": img, "mime": "image/jpeg"}},
		"set_profile_name":          {"name": "Example Name"},
		"set_profile_status":        {"text": "Example about"},
	}
}

var allowlistOnlyTools = []string{"cancel_pending_action", "confirm_pending_action", "get_chat_authorization", "list_pending_actions"}

// CRITICAL GUARD (1/2): every registered tool is classified, and nothing that needs a write scope is classified as harmless.
func TestAllowlistGuardEveryToolClassified(t *testing.T) {
	off, on := newAlEnv(t, false), newAlEnv(t, true)
	offNames, onNames := off.toolNames(), on.toolNames()
	want := append(slices.Clone(offNames), allowlistOnlyTools...)
	sort.Strings(want)
	if !slices.Equal(onNames, want) {
		t.Fatalf("enabled must add exactly %v\noff=%v\non=%v", allowlistOnlyTools, offNames, onNames)
	}
	for _, n := range onNames {
		if toolClasses[n] == classUnknown {
			t.Errorf("tool %q is not classified in toolClasses (allowlist_policy.go)", n)
		}
	}
	for n := range toolClasses {
		if !slices.Contains(onNames, n) {
			t.Errorf("toolClasses has %q, which is not a registered tool", n)
		}
	}
	// a tool that a key without send/groups cannot call is a write tool, unless reviewed and listed here
	reviewed := map[string]bool{"engage_kill_switch": true, "confirm_pending_action": true, "cancel_pending_action": true}
	args := guardArgs()
	for _, e := range []*alEnv{off, on} {
		ro := e.connect("read media admin_read")
		for _, n := range e.toolNames() {
			a := args[n]
			if n == "engage_kill_switch" {
				a = map[string]any{"reason": "x"}
			} else if n == "confirm_pending_action" || n == "cancel_pending_action" {
				a = map[string]any{"approval_id": "apr_x"}
			}
			c := toolClasses[n]
			if c == classRead || c == classLocal && !reviewed[n] {
				a = probeArgs(n)
			}
			_, code := e.callAs(ro, n, a)
			if strings.HasPrefix(code, "sdk_error") {
				t.Errorf("%s: probe arguments are invalid: %s", n, code)
			}
			isWrite := c == classWrite || c == classEphemeral
			if code == "forbidden" && !isWrite && !reviewed[n] {
				t.Errorf("%s needs a write scope but is classified as harmless", n)
			}
			if isWrite && code != "forbidden" {
				t.Errorf("%s is a write tool reachable without a write scope (code %q)", n, code)
			}
		}
		if e.fw.count() != 0 {
			t.Fatalf("a key without write scopes reached WhatsApp: %v", e.fw.effects)
		}
	}
	for n, c := range toolClasses {
		if (c == classWrite || c == classEphemeral) != (args[n] != nil) {
			t.Errorf("%s: guardArgs and toolClasses disagree", n)
		}
	}
}

// probeArgs: valid arguments for the tools that are not writes.
func probeArgs(n string) map[string]any {
	switch n {
	case "get_chat", "list_messages":
		return map[string]any{"chat_jid": alFriend}
	case "request_history_backfill":
		return map[string]any{"chat_jid": alFriend}
	case "get_group_info":
		return map[string]any{"chat_jid": alGroup}
	case "get_contact", "get_profile_picture":
		return map[string]any{"jid": alFriend}
	case "get_message", "get_message_context", "get_media", "get_transcription", "redownload_media":
		return map[string]any{"ref": "m_1"}
	case "search_messages", "search_contacts":
		return map[string]any{"query": "incoming"}
	case "get_updates":
		return map[string]any{"after_seq": 0}
	case "create_upload":
		return map[string]any{"file_name": "a.pdf", "mime": "application/pdf", "size_bytes": 10}
	case "get_chat_authorization":
		return map[string]any{"chat": alFriend}
	}
	return map[string]any{}
}

// CRITICAL GUARD (2/2): every write tool, called for real, is stopped by the allowlist; no other tool reaches WhatsApp.
func TestAllowlistGuardEveryWriteToolEnforced(t *testing.T) {
	names := newAlEnv(t, true).toolNames()
	for _, n := range names {
		c, args := toolClasses[n], guardArgs()[n]
		t.Run(n, func(t *testing.T) {
			if c == classRead || c == classLocal {
				e := newAlEnv(t, true) // empty list
				a := probeArgs(n)
				switch n {
				case "engage_kill_switch":
					a = map[string]any{"reason": "x"}
				case "confirm_pending_action", "cancel_pending_action":
					a = map[string]any{"approval_id": "apr_x"}
				}
				_, code := e.call(n, a)
				if code == "chat_not_authorized" || strings.HasPrefix(code, "sdk_error") {
					t.Fatalf("must work for every chat, got %q", code)
				}
				if e.fw.count() != 0 {
					t.Fatalf("classified as harmless but reached WhatsApp: %v", e.fw.effects)
				}
				return
			}
			if args == nil {
				t.Fatal("no guardArgs for this tool")
			}
			if ownAccountTools[n] { // no target chat: runs directly with an empty list, and nothing is staged
				for _, on := range []bool{true, false} {
					e := newAlEnv(t, on)
					if out := e.ok(n, args); out["status"] != "done" || out["approval_required"] != nil || e.fw.count() != 1 ||
						e.str(`SELECT COUNT(*) FROM pending_approvals`) != "0" || e.str(`SELECT to_jid FROM send_audit WHERE outcome='sent'`) != alOwn {
						t.Fatalf("own account, allowlist=%t: %v %v", on, out, e.fw.effects)
					}
				}
				return
			}
			// enabled + empty: blocked, nothing staged, blocked attempt audited
			e := newAlEnv(t, true)
			e.fails("chat_not_authorized", n, args)
			if e.fw.count() != 0 || e.str(`SELECT COUNT(*) FROM pending_approvals`) != "0" || e.str(`SELECT COUNT(*) FROM send_audit WHERE outcome='blocked' AND block_reason='chat_not_authorized'`) != "1" {
				t.Fatalf("none: effects=%v", e.fw.effects)
			}
			// read: two steps, or refused
			e.allow(allowlist.Read, alFriend, alGroup, alNew)
			if c == classEphemeral {
				e.fails("approval_not_supported_for_read_level", n, args)
				if e.fw.count() != 0 || e.str(`SELECT COUNT(*) FROM pending_approvals`) != "0" {
					t.Fatal("ephemeral at read level had an effect")
				}
			} else {
				id := e.staged(n, args)
				if e.str(`SELECT tool_name||state FROM pending_approvals WHERE id=?`, id) != n+"pending" {
					t.Fatal("pending row")
				}
				out := e.ok("confirm_pending_action", map[string]any{"approval_id": id})
				if e.fw.count() != 1 || out["tool_name"] != n || out["result"] == nil {
					t.Fatalf("confirm: effects=%v out=%v", e.fw.effects, out)
				}
				if e.str(`SELECT auth_mode||approval_id FROM send_audit WHERE outcome='sent'`) != "approved"+id {
					t.Fatal("audit of an approved action")
				}
				e.fails("approval_already_resolved", "confirm_pending_action", map[string]any{"approval_id": id})
				if e.fw.count() != 1 {
					t.Fatalf("executed twice: %v", e.fw.effects)
				}
				if strings.Contains(e.str(`SELECT COALESCE(result_json,'') FROM pending_approvals`), "chat.whatsapp.com") {
					t.Fatal("invite link stored")
				}
			}
			// auto: runs directly
			e = newAlEnv(t, true)
			e.allow(allowlist.Auto, alFriend, alGroup, alNew)
			if out := e.ok(n, args); out["approval_required"] != nil || e.fw.count() != 1 {
				t.Fatalf("auto: %v %v", out, e.fw.effects)
			}
			if e.str(`SELECT auth_mode FROM send_audit WHERE outcome='sent'`) != "auto" {
				t.Fatal("audit of an automatic action")
			}
			// disabled: as always
			e = newAlEnv(t, false)
			e.ok(n, args)
			if e.fw.count() != 1 || e.str(`SELECT COALESCE(auth_mode,'-') FROM send_audit WHERE outcome='sent'`) != "-" {
				t.Fatalf("disabled: %v", e.fw.effects)
			}
		})
	}
}

// A tool nobody classified refuses while the allowlist is enabled, whatever its handler does.
func TestAllowlistUnclassifiedToolRefuses(t *testing.T) {
	e := newAlEnv(t, true)
	srv := mcp.NewServer(&mcp.Implementation{Name: "x", Version: "1"}, nil)
	ran := false
	addTool(srv, e.d, "brand_new_tool", "x", "read", func(context.Context, NoIn) (CancelOut, string) { ran = true; return CancelOut{}, "" })
	auth := mcpauth.RequireBearerToken(func(context.Context, string, *http.Request) (*mcpauth.TokenInfo, error) {
		return TokenInfo("k", []string{"read"}, "", time.Time{}), nil
	}, &mcpauth.RequireBearerTokenOptions{AllowMissingExpiration: true})
	ts := httptest.NewServer(auth(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})))
	defer ts.Close()
	e.url = ts.URL
	if _, code := e.callAs(e.connect("read"), "brand_new_tool", nil); code != "chat_not_authorized" || ran {
		t.Fatalf("code=%q ran=%v", code, ran)
	}
}

func TestAllowlistDisabledSurfaceUnchanged(t *testing.T) {
	off, nilEngine := newAlEnv(t, false), newAlEnv(t, false)
	nilEngine.d.Allow = nil
	dump := func(d *Deps) string {
		srv := New(d)
		h := httptest.NewServer(mcpauth.RequireBearerToken(func(context.Context, string, *http.Request) (*mcpauth.TokenInfo, error) {
			return TokenInfo("k", []string{"read"}, "", time.Time{}), nil
		}, &mcpauth.RequireBearerTokenOptions{AllowMissingExpiration: true})(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})))
		defer h.Close()
		off.url = h.URL
		s := off.connect("read")
		l, err := s.ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(l.Tools)
		return s.InitializeResult().Instructions + string(b)
	}
	a, b := dump(off.d), dump(nilEngine.d)
	if a != b || strings.Contains(a, "approval_required") {
		t.Fatal("a disabled allowlist changes the tools or the instructions")
	}
	m := off.ok("get_connection_status", nil)
	for k := range m {
		if strings.HasPrefix(k, "allowlist") || strings.HasPrefix(k, "pending_approvals") {
			t.Fatalf("status when disabled has %s", k)
		}
	}
	js, _ := json.Marshal(AdminStatus(context.Background(), off.d))
	if strings.Contains(string(js), "allowlist") {
		t.Fatal("/status when disabled mentions the allowlist")
	}
}

func TestApprovalExecutesExactContent(t *testing.T) {
	e := newAlEnv(t, true)
	e.allow(allowlist.Read, alFriend)
	id := e.staged("send_text", map[string]any{"to": alFriend, "text": "first line\nsecond ✅"})
	p := e.ok("list_pending_actions", nil)["pending"].([]any)
	if len(p) != 1 {
		t.Fatalf("pending: %v", p)
	}
	row := p[0].(map[string]any)
	if s := row["summary"].(string); !strings.Contains(s, "+15550000002") || !strings.HasSuffix(s, "first line\nsecond ✅") || row["approval_id"] != id || row["tool_name"] != "send_text" {
		t.Fatalf("summary: %v", row)
	}
	// extra arguments are refused: the content cannot be altered while confirming
	if _, code := e.call("confirm_pending_action", map[string]any{"approval_id": id, "text": "something else"}); !strings.HasPrefix(code, "sdk_error") {
		t.Fatalf("extra argument accepted: %q", code)
	}
	// different content is a different approval
	id2 := e.staged("send_text", map[string]any{"to": alFriend, "text": "other content"})
	if id2 == id {
		t.Fatal("same approval for different content")
	}
	out := e.ok("confirm_pending_action", map[string]any{"approval_id": id})
	if m := e.fw.lastMsg(); m.Text != "first line\nsecond ✅" || m.ChatJID != alFriend || e.fw.count() != 1 {
		t.Fatalf("sent %+v", m)
	}
	if r := out["result"].(map[string]any); r["status"] != "sent" || r["chat_jid"] != alFriend {
		t.Fatalf("result: %v", out)
	}
	if !strings.Contains(e.str(`SELECT result_json FROM pending_approvals WHERE id=?`, id), `"status":"sent"`) {
		t.Fatal("result_json")
	}
}

func TestApprovalMediaIsFrozen(t *testing.T) {
	e := newAlEnv(t, true)
	e.allow(allowlist.Read, alFriend)
	args := guardArgs()["send_media"]
	blob := func(id string) string { return filepath.Join(e.dir, "approval_"+id+".blob") }
	id := e.staged("send_media", args)
	orig, err := os.ReadFile(blob(id))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(e.str(`SELECT payload_json FROM pending_approvals WHERE id=?`, id), base64.StdEncoding.EncodeToString(orig)[:60]) {
		t.Fatal("media bytes inside the database")
	}
	e.ok("confirm_pending_action", map[string]any{"approval_id": id})
	if m := e.fw.lastMsg(); !bytes.Equal(m.Media.Data, orig) || m.Media.Caption != "a caption" {
		t.Fatal("media sent is not the approved media")
	}
	if _, err := os.Stat(blob(id)); !os.IsNotExist(err) {
		t.Fatal("media kept after execution")
	}
	// tampered file: refused for good
	id = e.staged("send_media", args)
	_ = os.WriteFile(blob(id), []byte("something else"), 0o600)
	e.fails("media_unavailable", "confirm_pending_action", map[string]any{"approval_id": id})
	if e.fw.count() != 1 || e.str(`SELECT state FROM pending_approvals WHERE id=?`, id) != "rejected" {
		t.Fatal("tampered media")
	}
	// cancel removes the file
	id = e.staged("send_media", args)
	e.ok("cancel_pending_action", map[string]any{"approval_id": id})
	if _, err := os.Stat(blob(id)); !os.IsNotExist(err) {
		t.Fatal("media kept after cancel")
	}
}

func TestApprovalLifecycle(t *testing.T) {
	e := newAlEnv(t, true)
	ctx := context.Background()
	e.allow(allowlist.Read, alFriend)
	text := func(s string) map[string]any { return map[string]any{"to": alFriend, "text": s} }
	confirm := func(id string) map[string]any { return map[string]any{"approval_id": id} }

	// cancel
	id := e.staged("send_text", text("a"))
	e.ok("cancel_pending_action", confirm(id))
	e.fails("approval_cancelled", "confirm_pending_action", confirm(id))
	e.fails("approval_cancelled", "cancel_pending_action", confirm(id))
	// expired
	id = e.staged("send_text", text("b"))
	if _, err := e.d.DB.Exec(`UPDATE pending_approvals SET expires_ts=? WHERE id=?`, time.Now().Add(-time.Second).UnixMilli(), id); err != nil {
		t.Fatal(err)
	}
	if n := len(e.ok("list_pending_actions", nil)["pending"].([]any)); n != 0 {
		t.Fatalf("expired approvals listed: %d", n)
	}
	e.fails("approval_expired", "confirm_pending_action", confirm(id))
	if e.str(`SELECT state FROM pending_approvals WHERE id=?`, id) != "expired" {
		t.Fatal("not marked expired")
	}
	// unknown
	e.fails("not_found", "confirm_pending_action", confirm("apr_unknown"))
	// removed from the allowlist → rejected, even if it is added again later
	id = e.staged("send_text", text("c"))
	if _, err := allowlist.Remove(ctx, e.d.DB, alFriend); err != nil {
		t.Fatal(err)
	}
	e.fails("chat_not_authorized", "confirm_pending_action", confirm(id))
	if e.str(`SELECT state FROM pending_approvals WHERE id=?`, id) != "rejected" {
		t.Fatal("not marked rejected")
	}
	e.allow(allowlist.Auto, alFriend)
	e.fails("approval_already_resolved", "confirm_pending_action", confirm(id))
	if e.fw.count() != 0 {
		t.Fatalf("effects: %v", e.fw.effects)
	}
	// downgrade auto → read applies to the very next send
	e.ok("send_text", text("d"))
	if _, err := allowlist.Set(ctx, e.d.DB, alFriend, allowlist.Read, nil); err != nil {
		t.Fatal(err)
	}
	id = e.staged("send_text", text("e"))
	// a guard that stops it before WhatsApp leaves it pending
	if _, err := e.d.KS.Engage(ctx, "read_only", "test", "cli"); err != nil {
		t.Fatal(err)
	}
	e.fails("kill_switch_active", "confirm_pending_action", confirm(id))
	if e.str(`SELECT state FROM pending_approvals WHERE id=?`, id) != "pending" {
		t.Fatal("a guard consumed the approval")
	}
	_ = e.d.KS.Off(ctx)
	e.ok("confirm_pending_action", confirm(id))
	if e.fw.count() != 2 {
		t.Fatalf("effects: %v", e.fw.effects)
	}
	// same client_request_id: same approval; other content with it is refused
	a := text("f")
	a["client_request_id"] = "req-1"
	id = e.staged("send_text", a)
	if e.staged("send_text", a) != id {
		t.Fatal("a repeated request created a second approval")
	}
	a["text"] = "g"
	e.fails("duplicate_request", "send_text", a)
	// edits expire with the edit window
	id = e.staged("edit_message", guardArgs()["edit_message"])
	if e.str(`SELECT expires_ts <= (SELECT ts FROM messages WHERE id=2)+15*60000 FROM pending_approvals WHERE id=?`, id) != "1" {
		t.Fatal("edit approval outlives the edit window")
	}
}

func TestConcurrentConfirmationsRunOnce(t *testing.T) {
	e := newAlEnv(t, true)
	e.allow(allowlist.Read, alFriend)
	id := e.staged("send_text", map[string]any{"to": alFriend, "text": "once"})
	var wg sync.WaitGroup
	var mu sync.Mutex
	codes := map[string]int{}
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := e.sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "confirm_pending_action", Arguments: map[string]any{"approval_id": id}})
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				codes["error"]++
			} else if !res.IsError {
				codes["ok"]++
			} else {
				codes["refused"]++
			}
		}()
	}
	wg.Wait()
	if codes["ok"] != 1 || codes["refused"] != 7 || e.fw.count() != 1 {
		t.Fatalf("%v effects=%v", codes, e.fw.effects)
	}
}

func TestApprovalScopes(t *testing.T) {
	e := newAlEnv(t, true)
	e.allow(allowlist.Read, alFriend, alGroup)
	idS := e.staged("send_text", map[string]any{"to": alFriend, "text": "x"})
	idG := e.staged("group_set_name", map[string]any{"group_jid": alGroup, "name": "x"})
	sendOnly, groupsOnly, readOnly := e.connect("read send"), e.connect("read groups"), e.connect("read")
	for _, c := range []struct {
		s  *mcp.ClientSession
		id string
	}{{sendOnly, idG}, {groupsOnly, idS}, {readOnly, idS}, {readOnly, idG}} {
		for _, tool := range []string{"confirm_pending_action", "cancel_pending_action"} {
			if _, code := e.callAs(c.s, tool, map[string]any{"approval_id": c.id}); code != "forbidden" {
				t.Fatalf("%s across scopes: %q", tool, code)
			}
		}
	}
	if _, code := e.callAs(sendOnly, "confirm_pending_action", map[string]any{"approval_id": idS}); code != "" {
		t.Fatal(code)
	}
	if _, code := e.callAs(groupsOnly, "confirm_pending_action", map[string]any{"approval_id": idG}); code != "" {
		t.Fatal(code)
	}
}

func TestAllowlistGroupVersusDM(t *testing.T) {
	e := newAlEnv(t, true)
	// a group does not authorize DMs with its members, nor adding strangers to it
	e.allow(allowlist.Auto, alGroup)
	e.ok("send_text", map[string]any{"to": alGroup, "text": "to the group"})
	e.fails("chat_not_authorized", "send_text", map[string]any{"to": alMember, "text": "x"})
	e.fails("chat_not_authorized", "group_add_participants", map[string]any{"group_jid": alGroup, "participants": []string{alNew}})
	// strictest level across the group and the people added
	e.allow(allowlist.Read, alNew)
	e.staged("group_add_participants", map[string]any{"group_jid": alGroup, "participants": []string{alNew}})
	e.fails("chat_not_authorized", "group_add_participants", map[string]any{"group_jid": alGroup, "participants": []string{alNew, alFriend}})
	e.fails("chat_not_authorized", "group_create", map[string]any{"name": "g", "participants": []string{alNew, alFriend}})
	e.allow(allowlist.Auto, alFriend)
	e.staged("group_create", map[string]any{"name": "g", "participants": []string{alNew, alFriend}})
	e.staged("group_create", map[string]any{"name": "nobody else"}) // nothing authorizes it: never automatic
	n := e.fw.count()
	e.ok("group_create", map[string]any{"name": "g", "participants": []string{alFriend}})
	if e.fw.count() != n+1 {
		t.Fatal("all auto: create runs directly")
	}
	// a person does not authorize the groups they are in
	e2 := newAlEnv(t, true)
	e2.allow(allowlist.Auto, alMember)
	e2.fails("chat_not_authorized", "send_text", map[string]any{"to": alGroup, "text": "x"})
	e2.fails("chat_not_authorized", "group_remove_participants", map[string]any{"group_jid": alGroup, "participants": []string{alMember}})
	e2.fails("chat_not_authorized", "react_to_message", map[string]any{"ref": "m_3", "emoji": "👍"})
}

func TestForwardChecksDestination(t *testing.T) {
	e := newAlEnv(t, true)
	sha := strings.Repeat("ab", 32)
	p := filepath.Join(e.dir, "stored.jpg")
	if err := os.WriteFile(p, testJPEG(), 0o600); err != nil {
		t.Fatal(err)
	}
	e.d.Send.CASPath = func(s string) string {
		if s == sha {
			return p
		}
		return ""
	}
	for _, q := range []string{
		`INSERT INTO media_files(sha256,size_bytes,mimetype,ext,rel_path,stored_ts) VALUES('` + sha + `',1,'image/jpeg','jpg','x',0)`,
		`INSERT INTO message_media(message_id,kind,mimetype,file_name,media_sha256,download_state) VALUES(3,'image','image/jpeg','their-file.jpg','` + sha + `','done')`,
	} {
		if _, err := e.d.DB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	fwd := func(to string) map[string]any {
		return map[string]any{"to": to, "kind": "image", "source": map[string]any{"message_ref": "m_3"}} // m_3 is in the group
	}
	e.allow(allowlist.Auto, alGroup) // authorizing the source is irrelevant
	e.fails("chat_not_authorized", "send_media", fwd(alFriend))
	e.allow(allowlist.Read, alFriend)
	e.staged("send_media", fwd(alFriend))
	if _, err := allowlist.Set(context.Background(), e.d.DB, alFriend, allowlist.Auto, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := allowlist.Remove(context.Background(), e.d.DB, alGroup); err != nil {
		t.Fatal(err)
	}
	e.ok("send_media", fwd(alFriend)) // and so is not authorizing it
}

func TestSelfChatExemptButExemptChatsAreNot(t *testing.T) {
	e := newAlEnv(t, true)
	e.d.Send.Svc.Cfg.ExemptChats = []string{alFriend} // exempt from rate limits only
	e.fails("chat_not_authorized", "send_text", map[string]any{"to": alFriend, "text": "x"})
	e.ok("send_text", map[string]any{"to": alOwn, "text": "note to self"})
	e.ok("send_text", map[string]any{"to": alOwnLID, "text": "another note"})
	if e.str(`SELECT COUNT(*) FROM send_audit WHERE outcome='sent' AND auth_mode='auto' AND limit_exempt='self_chat'`) != "2" {
		t.Fatal("audit of self-chat")
	}
}

func TestLIDTargets(t *testing.T) {
	e := newAlEnv(t, true)
	const lid = "900000000000002@lid"
	e.allow(allowlist.Auto, alFriend)
	if _, err := e.d.DB.Exec(`INSERT INTO jids(jid,kind,first_seen_ts,last_seen_ts) VALUES(?,'lid',0,0)`, lid); err != nil {
		t.Fatal(err)
	}
	if _, err := e.d.DB.Exec(`INSERT INTO chats(jid,type,updated_ts) VALUES(?,'dm',0)`, lid); err != nil {
		t.Fatal(err)
	}
	e.fails("chat_not_authorized", "send_text", map[string]any{"to": lid, "text": "x"})
	if m := e.ok("get_chat_authorization", map[string]any{"chat": lid}); m["level"] != "none" {
		t.Fatalf("unresolved LID: %v", m)
	}
	if _, err := e.d.DB.Exec(`INSERT INTO lid_pn_map(lid_jid,pn_jid,source,observed_ts) VALUES(?,?,'message',0)`, lid, alFriend); err != nil {
		t.Fatal(err)
	}
	e.ok("send_text", map[string]any{"to": lid, "text": "x"})
	if m := e.ok("get_chat_authorization", map[string]any{"chat": lid}); m["level"] != "auto" || m["matched_jid"] != alFriend {
		t.Fatalf("resolved LID: %v", m)
	}
}

func TestGetChatAuthorizationAndStatus(t *testing.T) {
	e := newAlEnv(t, true)
	ctx := context.Background()
	if _, err := allowlist.Add(ctx, e.d.DB, alFriend, allowlist.Read, "Example Friend"); err != nil {
		t.Fatal(err)
	}
	e.allow(allowlist.Auto, alGroup)
	for in, want := range map[string]string{alFriend: "read", "+1 555 000-0002": "read", alGroup: "auto", alMember: "none", alOwn: "auto"} {
		m := e.ok("get_chat_authorization", map[string]any{"chat": in})
		if m["level"] != want || m["allowlist_enabled"] != true {
			t.Errorf("%s: %v", in, m)
		}
		if want == "read" && (m["label"] != "Example Friend" || m["matched_jid"] != alFriend) {
			t.Errorf("match: %v", m)
		}
	}
	e.fails("invalid_argument", "get_chat_authorization", map[string]any{"chat": "Example Friend"})
	e.staged("send_text", map[string]any{"to": alFriend, "text": "x"})
	m := e.ok("get_connection_status", nil)
	if m["allowlist_enabled"] != true || m["allowlist_count"] != 2.0 || m["allowlist_read_count"] != 1.0 || m["allowlist_auto_count"] != 1.0 || m["pending_approvals_count"] != 1.0 || m["state"] != "online" {
		t.Fatalf("status: %v", m)
	}
	js, _ := json.Marshal(AdminStatus(ctx, e.d))
	if !strings.Contains(string(js), `"pending_approvals_count":1`) || strings.Contains(string(js), "Example Friend") {
		t.Fatalf("/status: %s", js)
	}
	if !strings.Contains(e.sess.InitializeResult().Instructions, contract.AllowlistInstructions) {
		t.Fatal("instructions")
	}
}

// Third-party text that is part of a pending action stays inside untrusted_content.
func TestApprovalKeepsThirdPartyContentUntrusted(t *testing.T) {
	e := newAlEnv(t, true)
	e.allow(allowlist.Read, alGroup)
	m := e.ok("reply_to_message", map[string]any{"quoted": map[string]any{"ref": "m_3"}, "text": "my reply"})
	if u, _ := m["untrusted_content"].(map[string]any); u["quoted_text"] != "third-party words" {
		t.Fatalf("quoted text: %v", m)
	}
	delete(m, "untrusted_content")
	b, _ := json.Marshal(m)
	if strings.Contains(string(b), "third-party words") || !strings.Contains(string(b), "quoting message GIN1") {
		t.Fatalf("summary: %s", b)
	}
}

func TestDryRunNeverStages(t *testing.T) {
	e := newAlEnv(t, true)
	args := map[string]any{"to": alFriend, "text": "x", "dry_run": true}
	e.fails("chat_not_authorized", "send_text", args)
	e.allow(allowlist.Read, alFriend)
	if m := e.ok("send_text", args); m["status"] != "would_send" || e.str(`SELECT COUNT(*) FROM pending_approvals`) != "0" || e.fw.count() != 0 {
		t.Fatalf("dry run: %v", m)
	}
}

func TestUnreadableAllowlistBlocks(t *testing.T) {
	e := newAlEnv(t, true)
	e.allow(allowlist.Auto, alFriend)
	if _, err := e.d.DB.Exec(`DROP TABLE chat_allowlist`); err != nil {
		t.Fatal(err)
	}
	e.fails("chat_not_authorized", "send_text", map[string]any{"to": alFriend, "text": "x"})
	if e.fw.count() != 0 {
		t.Fatal("sent with an unreadable allowlist")
	}
}
