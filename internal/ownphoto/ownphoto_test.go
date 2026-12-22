package ownphoto

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/store/sqlite"
	"wa-mcp/internal/wa"
)

const own = "15550000001@s.whatsapp.net"

type fakeWA struct {
	mu      sync.Mutex
	offline bool
	photos  [][]byte
	gets    []string
	err     error
	onSet   func()
}

func (f *fakeWA) IsConnected() bool { f.mu.Lock(); defer f.mu.Unlock(); return !f.offline }
func (f *fakeWA) OwnJID() string    { return own }
func (f *fakeWA) GetProfilePicture(_ context.Context, jid string, _ bool) (*wa.ProfilePictureInfo, error) {
	f.gets = append(f.gets, jid)
	if f.err != nil {
		return nil, f.err
	}
	return &wa.ProfilePictureInfo{ID: "42", URL: "https://pps.example/p?a=1&b=2"}, nil
}
func (f *fakeWA) SetOwnProfilePhoto(_ context.Context, b []byte) (string, error) {
	if f.onSet != nil {
		f.onSet()
	}
	f.photos = append(f.photos, b)
	return "43", f.err
}

type env struct {
	t    *testing.T
	s    *Service
	f    *fakeWA
	cli  CLI
	logs *bytes.Buffer
}

func setup(t *testing.T) *env {
	dir := t.TempDir()
	ctl, up := filepath.Join(dir, "control"), filepath.Join(dir, "uploads")
	for _, d := range []string{ctl, up} {
		if err := os.Mkdir(d, 0o750); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	f, logs := &fakeWA{}, &bytes.Buffer{}
	return &env{t: t, f: f, logs: logs,
		s: &Service{Client: f, KS: &killswitch.KS{DB: db, SentinelPath: filepath.Join(ctl, "KILL")}, ControlDir: ctl, UploadsDir: up,
			Log: slog.New(slog.NewTextHandler(logs, nil)), Poll: 5 * time.Millisecond},
		cli: CLI{ControlDir: ctl, UploadsDir: up, Timeout: 10 * time.Second, Poll: 5 * time.Millisecond}}
}

func (e *env) upload(name string, w, h int) string {
	e.t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, image.NewGray(image.Rect(0, 0, w, h))); err != nil {
		e.t.Fatal(err)
	}
	return e.write(name, b.Bytes())
}

func (e *env) write(name string, b []byte) string {
	e.t.Helper()
	p := filepath.Join(e.s.UploadsDir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		e.t.Fatal(err)
	}
	return p
}

func (e *env) request(r request) {
	e.t.Helper()
	if r.ExpiresMS == 0 {
		r.ExpiresMS = time.Now().Add(time.Minute).UnixMilli()
	}
	if err := writeAtomic(filepath.Join(e.s.ControlDir, RequestFile), r); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) pending() bool {
	_, err := os.Stat(filepath.Join(e.s.ControlDir, RequestFile))
	return err == nil
}

func (e *env) result() Result {
	e.t.Helper()
	var r Result
	if err := readJSON(filepath.Join(e.s.ControlDir, ResultFile), &r); err != nil {
		e.t.Fatal(err)
	}
	return r
}

// CLI and running service together, through the real files.
func TestSetAndGetEndToEnd(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.s.Run(ctx); close(done) }()
	set := e.cli.Set(ctx, e.upload("secret-name.png", 1600, 900))
	get := e.cli.Get(ctx)
	cancel()
	<-done
	if set != (Result{OK: true, PictureID: "43"}) {
		t.Fatalf("set: %+v", set)
	}
	if get != (Result{OK: true, PictureID: "42", URL: "https://pps.example/p?a=1&b=2"}) {
		t.Fatalf("get: %+v", get)
	}
	if len(e.f.photos) != 1 || len(e.f.gets) != 1 || e.f.gets[0] != own {
		t.Fatalf("photos=%d gets=%v", len(e.f.photos), e.f.gets)
	}
	c, err := jpeg.DecodeConfig(bytes.NewReader(e.f.photos[0]))
	if err != nil || c.Width != 640 || c.Height != 640 {
		t.Fatalf("not a 640x640 JPEG: %+v %v", c, err)
	}
	if left, _ := os.ReadDir(e.s.ControlDir); len(left) != 0 {
		t.Fatalf("files left in the control directory: %v", left)
	}
	for _, s := range []string{"secret-name", "pps.example", own, "picture_id"} {
		if strings.Contains(e.logs.String(), s) {
			t.Fatalf("log contains %q: %s", s, e.logs)
		}
	}
}

func TestSmallImageIsNotEnlarged(t *testing.T) {
	e := setup(t)
	e.request(request{ID: "a", Op: OpSet, Path: e.upload("p.png", 100, 200)})
	e.s.tick(context.Background())
	c, err := jpeg.DecodeConfig(bytes.NewReader(e.f.photos[0]))
	if err != nil || c.Width != 100 || c.Height != 100 {
		t.Fatalf("%+v %v", c, err)
	}
}

func TestRequestConsumedOnceBeforeActing(t *testing.T) {
	e := setup(t)
	e.f.err = errors.New("failure") // a failure must not cause a retry either
	e.f.onSet = func() {
		if e.pending() {
			t.Error("request still present while acting")
		}
	}
	e.request(request{ID: "a", Op: OpSet, Path: e.upload("p.png", 100, 100)})
	for range 3 {
		e.s.tick(context.Background())
	}
	if len(e.f.photos) != 1 || e.pending() {
		t.Fatalf("calls=%d pending=%v", len(e.f.photos), e.pending())
	}
}

func TestKillSwitch(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		mode, op, want string
		offline        bool
	}{
		{"read_only", OpSet, "kill_switch_active", false},
		{"halt", OpSet, "kill_switch_active", true},
		{"halt", OpGet, "kill_switch_active", true},
		{"read_only", OpGet, "", false}, // a read
		{"sentinel", OpSet, "kill_switch_active", false},
	} {
		e := setup(t)
		e.f.offline = c.offline
		if c.mode == "sentinel" {
			if err := os.WriteFile(e.s.KS.SentinelPath, nil, 0o600); err != nil {
				t.Fatal(err)
			}
		} else if _, err := e.s.KS.Engage(ctx, c.mode, "test", "cli"); err != nil {
			t.Fatal(err)
		}
		e.request(request{ID: "a", Op: c.op, Path: e.upload("p.png", 100, 100)})
		e.s.tick(ctx)
		if r := e.result(); r.Error != c.want || r.OK != (c.want == "") {
			t.Errorf("%s/%s: %+v", c.mode, c.op, r)
		}
		if len(e.f.photos) != 0 || e.pending() {
			t.Errorf("%s/%s: calls=%d pending=%v", c.mode, c.op, len(e.f.photos), e.pending())
		}
	}
	// state unreadable → refused
	e := setup(t)
	e.s.KS.DB.Close()
	e.request(request{ID: "a", Op: OpSet, Path: e.upload("p.png", 100, 100)})
	e.s.tick(ctx)
	if r := e.result(); r.Error != "kill_switch_active" || len(e.f.photos) != 0 {
		t.Fatalf("%+v", r)
	}
}

func TestOfflineWaitsThenExpires(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.f.offline = true
	r := request{ID: "a", Op: OpSet, Path: e.upload("p.png", 100, 100)}
	e.request(r)
	e.s.tick(ctx)
	if !e.pending() {
		t.Fatal("request consumed while offline")
	}
	r.ExpiresMS = time.Now().Add(-time.Second).UnixMilli()
	e.request(r)
	e.f.offline = false // back online, but too late
	e.s.tick(ctx)
	if res := e.result(); res.Error != "not_connected" || e.pending() || len(e.f.photos) != 0 {
		t.Fatalf("%+v calls=%d", res, len(e.f.photos))
	}
}

func TestErrors(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	outside := filepath.Join(filepath.Dir(e.s.UploadsDir), "outside.png")
	b, err := os.ReadFile(e.upload("ok.png", 100, 100))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(outside, b, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(e.s.UploadsDir, "link.png")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{outside, link, e.s.UploadsDir, e.s.UploadsDir + "/../outside.png", "ok.png", e.s.UploadsDir + "/missing.png", e.write("empty", nil)} {
		if e.cli.CheckFile(p) == nil {
			t.Errorf("CLI accepted %s", p)
		}
		e.request(request{ID: "a", Op: OpSet, Path: p}) // the service does not trust the CLI's check
		e.s.tick(ctx)
		if r := e.result(); r.OK || r.Error != "invalid_file" {
			t.Errorf("%s: %+v", p, r)
		}
	}
	e.request(request{ID: "a", Op: OpSet, Path: e.write("text.jpg", []byte("not an image"))})
	e.s.tick(ctx)
	if r := e.result(); r.Error != "image_decode_failed" && r.Error != "image_mime_unsupported" {
		t.Errorf("text: %+v", r)
	}
	e.request(request{ID: "a", Op: "other"})
	e.s.tick(ctx)
	if r := e.result(); r.Error != "invalid_request" {
		t.Errorf("op: %+v", r)
	}
	if len(e.f.photos) != 0 {
		t.Fatalf("calls=%d", len(e.f.photos))
	}
	for err, want := range map[error]string{
		wa.ErrProfilePicInvalidImage: "invalid_image", wa.ErrProfilePicNotConnected: "not_connected", wa.ErrProfilePicNotSet: "not_set",
		context.DeadlineExceeded: "timeout", errors.New("raw detail " + own): "whatsapp_error",
	} {
		e.f.err = err
		e.request(request{ID: "a", Op: OpSet, Path: filepath.Join(e.s.UploadsDir, "ok.png")})
		e.s.tick(ctx)
		if r := e.result(); r != (Result{ID: "a", Error: want}) {
			t.Errorf("%v: %+v", err, r)
		}
	}
	if strings.Contains(e.logs.String(), "raw detail") {
		t.Fatal("library error logged")
	}
	if err := os.WriteFile(filepath.Join(e.s.ControlDir, RequestFile), []byte("junk"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.s.tick(ctx)
	if r := e.result(); r.Error != "invalid_request" || e.pending() {
		t.Errorf("junk: %+v", r)
	}
}

// No service running: the CLI ignores someone else's result, gives up and withdraws its request.
func TestCLITimeoutAndBusy(t *testing.T) {
	e := setup(t)
	e.cli.Timeout = 50 * time.Millisecond
	if r := e.cli.Get(context.Background()); r != failed("no_response") || e.pending() {
		t.Fatalf("%+v pending=%v", r, e.pending())
	}
	e.request(request{ID: "other", Op: OpGet})
	if r := e.cli.Get(context.Background()); r != failed("busy") || !e.pending() {
		t.Fatalf("%+v pending=%v", r, e.pending())
	}
}
