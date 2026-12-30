// Package ownphoto sets and reads the account's OWN profile photo on behalf of the local CLI
// (`wa-mcp profile-photo`). The MCP tool set_profile_photo is separate (internal/send.ProfileService, scope `profile`);
// both share the image processing and the WhatsApp call.
//
// The CLI never opens a WhatsApp session. It leaves a request file in the control directory (like PAIR_PHONE) and
// the running service, which owns the only session, answers in a result file. Timeline of a request:
//
//	0 s             request written, valid for PickupWindow
//	≤ PickupWindow  the service deletes the request, THEN acts (at most once), within opTimeout
//	RequestTimeout  the CLI gives up; by then the request has expired, so it can never run later
package ownphoto

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/send"
	"wa-mcp/internal/wa"
)

const (
	RequestFile = "PROFILE_PHOTO"
	ResultFile  = "PROFILE_PHOTO.result"

	OpSet = "set"
	OpGet = "get"

	RequestTimeout = 60 * time.Second // how long the CLI waits
	PickupWindow   = 30 * time.Second // how long a request stays valid (e.g. while reconnecting)
	opTimeout      = 25 * time.Second // PickupWindow + poll + opTimeout < RequestTimeout

	MaxFileBytes = send.ProfilePhotoMaxBytes // a local file, so larger than the inline MCP limit; pixels are limited by internal/send
)

type request struct {
	ID        string `json:"id"`
	Op        string `json:"op"`
	Path      string `json:"path,omitempty"`
	ExpiresMS int64  `json:"expires_ms"`
}

// Result is what the CLI prints. Error is a code, never a library message (which could contain a JID or a URL).
type Result struct {
	ID        string `json:"id,omitempty"` // matches the request; not printed
	OK        bool   `json:"ok"`
	PictureID string `json:"picture_id,omitempty"`
	URL       string `json:"url,omitempty"`
	Error     string `json:"error,omitempty"`
}

func failed(code string) Result { return Result{Error: code} }

var errInvalidFile = errors.New("invalid_file")

// readUpload reads a regular file inside uploadsDir. os.Root keeps symbolic links from leading outside.
func readUpload(uploadsDir, path string) ([]byte, error) {
	rel, err := filepath.Rel(uploadsDir, path)
	if err != nil || !filepath.IsAbs(path) || !filepath.IsLocal(rel) {
		return nil, fmt.Errorf("%w: the file must be inside %s", errInvalidFile, uploadsDir)
	}
	root, err := os.OpenRoot(uploadsDir)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot open the uploads directory", errInvalidFile)
	}
	defer root.Close()
	st, err := root.Lstat(rel)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%w: file not found or not accessible", errInvalidFile)
	case !st.Mode().IsRegular():
		return nil, fmt.Errorf("%w: not a regular file", errInvalidFile)
	case st.Size() == 0 || st.Size() > MaxFileBytes:
		return nil, fmt.Errorf("%w: size must be 1 byte to %d MiB", errInvalidFile, MaxFileBytes>>20)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot be read (check its permissions)", errInvalidFile)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read error", errInvalidFile)
	}
	return b, nil
}

// writeAtomic: the reader on the other side never sees half a file.
func writeAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func readJSON(path string, v any) error {
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// ---------- CLI side ----------

// CLI writes a request and waits for the answer of the running service.
type CLI struct {
	ControlDir, UploadsDir string
	Timeout, Pickup, Poll  time.Duration // zero = defaults (tests shorten them)
}

func (c CLI) Set(ctx context.Context, path string) Result {
	path = filepath.Clean(path)
	return c.do(ctx, request{Op: OpSet, Path: path})
}

func (c CLI) Get(ctx context.Context) Result { return c.do(ctx, request{Op: OpGet}) }

// CheckFile validates the file before anything is requested; its error says what is wrong.
func (c CLI) CheckFile(path string) error {
	_, err := readUpload(c.UploadsDir, filepath.Clean(path))
	return err
}

func (c CLI) do(ctx context.Context, r request) Result {
	timeout, pickup, poll := orDur(c.Timeout, RequestTimeout), orDur(c.Pickup, PickupWindow), orDur(c.Poll, 250*time.Millisecond)
	reqPath, resPath := filepath.Join(c.ControlDir, RequestFile), filepath.Join(c.ControlDir, ResultFile)
	var old request
	if err := readJSON(reqPath, &old); err == nil && time.Now().UnixMilli() <= old.ExpiresMS {
		return failed("busy")
	}
	_ = os.Remove(resPath) // left behind by an interrupted command
	r.ID, r.ExpiresMS = rand.Text(), time.Now().Add(pickup).UnixMilli()
	if err := writeAtomic(reqPath, r); err != nil {
		return failed("control_dir_not_writable")
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		var res Result
		if err := readJSON(resPath, &res); err == nil && res.ID == r.ID {
			_ = os.Remove(resPath)
			res.ID = ""
			return res
		}
		select {
		case <-ctx.Done():
			var cur request // withdraw the request, but only our own
			if err := readJSON(reqPath, &cur); err == nil && cur.ID == r.ID {
				_ = os.Remove(reqPath)
			}
			return failed("no_response")
		case <-time.After(poll):
		}
	}
}

func orDur(v, def time.Duration) time.Duration {
	if v > 0 {
		return v
	}
	return def
}

// ---------- Service side ----------

// Service answers the requests inside the running process, with its existing session.
type Service struct {
	Client     wa.OwnProfileClient
	KS         *killswitch.KS
	ControlDir string
	UploadsDir string
	Log        *slog.Logger
	Poll       time.Duration // zero = 2 s
}

func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(orDur(s.Poll, 2*time.Second))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.tick(ctx)
		}
	}
}

func (s *Service) ready() bool { return s.Client.IsConnected() && s.Client.OwnJID() != "" }

func (s *Service) tick(ctx context.Context) {
	path := filepath.Join(s.ControlDir, RequestFile)
	var r request
	err := readJSON(path, &r)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	expired := time.Now().UnixMilli() > r.ExpiresMS
	var blocked bool
	if err == nil && !expired {
		// a blocked request is refused at once, even offline ('halt' closes the connection); otherwise wait for it
		if blocked = s.blocked(ctx, r.Op); !blocked && !s.ready() {
			return
		}
	}
	// Exactly once: without a successful removal nothing is done, and from here on nothing is retried.
	if rmErr := os.Remove(path); rmErr != nil {
		if !errors.Is(rmErr, os.ErrNotExist) {
			s.Log.Warn("own profile photo: cannot remove the request; ignored")
		}
		return
	}
	var res Result
	switch {
	case err != nil:
		res = failed("invalid_request")
	case expired:
		res = failed("not_connected") // nobody could serve it in time; too late to act now
	case blocked:
		res = failed("kill_switch_active")
	default:
		octx, cancel := context.WithTimeout(ctx, opTimeout)
		res = s.handle(octx, r)
		cancel()
	}
	res.ID = r.ID
	if err := writeAtomic(filepath.Join(s.ControlDir, ResultFile), res); err != nil {
		s.Log.Error("own profile photo: cannot write the result")
	}
	op := r.Op
	if op != OpSet && op != OpGet {
		op = "unknown"
	}
	s.Log.Info("own profile photo: request finished", "op", op, "ok", res.OK, "code", res.Error)
}

// blocked: any kill switch mode blocks set; get is a read, so (like get_profile_picture) only 'halt' blocks it.
// If the state cannot be read, the request is refused.
func (s *Service) blocked(ctx context.Context, op string) bool {
	st, err := s.KS.Get(ctx)
	if err != nil {
		return true
	}
	if op == OpGet {
		return st.State == "halt"
	}
	return st.State != "off"
}

func (s *Service) handle(ctx context.Context, r request) Result {
	switch r.Op {
	case OpGet:
		info, err := s.Client.GetProfilePicture(ctx, s.Client.OwnJID(), false)
		if err != nil {
			return failed(errCode(err))
		}
		if info == nil || info.URL == "" {
			return failed("not_set")
		}
		return Result{OK: true, PictureID: info.ID, URL: info.URL}
	case OpSet:
		raw, err := readUpload(s.UploadsDir, r.Path)
		if err != nil {
			return failed("invalid_file")
		}
		jpeg, _, e := send.ProcessProfilePhoto(raw, MaxFileBytes)
		if e != nil {
			if e.Rule != "" {
				return failed(e.Rule)
			}
			return failed(e.Code)
		}
		if s.blocked(ctx, r.Op) { // engaged while the image was being converted
			return failed("kill_switch_active")
		}
		id, err := s.Client.SetOwnProfilePhoto(ctx, jpeg)
		if err != nil {
			return failed(errCode(err))
		}
		return Result{OK: true, PictureID: id}
	}
	return failed("invalid_request")
}

func errCode(err error) string {
	switch {
	case errors.Is(err, wa.ErrProfilePicNotSet):
		return "not_set"
	case errors.Is(err, wa.ErrProfilePicUnauthorized):
		return "unauthorized"
	case errors.Is(err, wa.ErrProfilePicNotConnected):
		return "not_connected"
	case errors.Is(err, wa.ErrProfilePicInvalidImage):
		return "invalid_image"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	}
	return "whatsapp_error"
}
