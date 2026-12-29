// Package mcpserver: MCP server (go-sdk, stateless streamable HTTP) and tool registration.
// Rules: FIXED descriptions (never interpolate data) and always with contract.UntrustedNotice;
// every call goes through the scope check and is recorded in tool_calls (arguments redacted).
package mcpserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"
	"wa-mcp/internal/alert"

	mcpauth "github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/contract"
	"wa-mcp/internal/feed"
	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/profilepic"
	"wa-mcp/internal/state"
)

var AppVersion = "dev"

type Deps struct {
	DB             *sql.DB
	State          *state.State
	KS             *killswitch.KS
	Log            *slog.Logger
	SendEnabled    bool
	WAVersion      string
	Loc            *time.Location
	WarnExpiryDays int
	WebhookEnabled bool
	MediaPaused    func() bool
	Media          *MediaDeps
	Transcribe     func() // wakes the transcription worker (nil = transcription disabled)
	Backfill       func(ctx context.Context, chatJID string, count int) (anchorRef string, code string)
	Send           *SendDeps // Stage 4 (nil = sending tools not registered)
	// get_profile_picture (scope read; nil = tool not registered, e.g. stub mode)
	ProfilePic *profilepic.Service
	// get_updates long-poll (wait_seconds). Feed is signalled after each commit that may add feed events
	// (nil = a waiting call only looks again at its deadline). Stop is closed on shutdown and releases the waiters.
	Feed *feed.Notifier
	Stop <-chan struct{}
	// Stage 5 (operations)
	Alerts        *alert.Hub
	MediaDir      string
	DBDir         string
	BackupMaxAgeH int // alert if the last database backup is older than this many hours (0 = 30)
}

// ToolNames records the exposed names (used in the contract tests).
var ToolNames []string

// errDetail: optional error details (retry_after_s, details) set by the handler via setErr.
type errDetail struct {
	retry   int
	details any
}
type ctxErrKey struct{}

func setErr(ctx context.Context, retry int, details any) {
	if d, ok := ctx.Value(ctxErrKey{}).(*errDetail); ok {
		d.retry, d.details = retry, details
	}
}

func toolErrorD(code string, d *errDetail) *mcp.CallToolResult {
	e := contract.NewError(code)
	if d != nil {
		e.RetryAfter, e.Details = d.retry, d.details
	}
	b, _ := json.Marshal(e)
	return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{&mcp.TextContent{Text: string(b)}}, StructuredContent: e}
}

func keyFrom(req *mcp.CallToolRequest) (keyID, ip string, scopes []string) {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return "", "", nil
	}
	ti := req.Extra.TokenInfo
	if v, ok := ti.Extra["ip"].(string); ok {
		ip = v
	}
	return ti.UserID, ip, ti.Scopes
}

func has(scopes []string, s string) bool {
	for _, x := range scopes {
		if x == s {
			return true
		}
	}
	return false
}

// redact: only argument names and short values; never message text/base64.
func redact(in any) string {
	b, _ := json.Marshal(in)
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return "{}"
	}
	for k, v := range m {
		if s, ok := v.(string); ok {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "text") || strings.Contains(lk, "caption") || strings.Contains(lk, "base64") || strings.Contains(lk, "reason") || lk == "query" ||
				lk == "name" || lk == "description" {
				m[k] = fmt.Sprintf("<%d chars>", len([]rune(s)))
			} else if len(s) > 120 {
				m[k] = s[:120]
			}
		}
	}
	out, _ := json.Marshal(m)
	return string(out)
}

// addTool wraps the handler with scope + audit + fixed description with notice.
func addTool[In, Out any](s *mcp.Server, d *Deps, name, desc, scope string, h func(context.Context, In) (Out, string)) {
	ToolNames = append(ToolNames, name)
	t := &mcp.Tool{Name: name, Description: desc + " " + contract.UntrustedNotice}
	mcp.AddTool(s, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		start := time.Now()
		var zero Out
		keyID, ip, scopes := keyFrom(req)
		code := ""
		ed := &errDetail{}
		var out Out
		if !has(scopes, scope) {
			code = "forbidden"
		} else {
			hctx := context.WithValue(context.WithValue(ctx, ctxKeyID{}, keyID), ctxErrKey{}, ed)
			hctx = context.WithValue(hctx, ctxGone{}, goneFrom(req))
			out, code = h(context.WithValue(hctx, ctxIP{}, ip), in)
		}
		if d.DB != nil {
			_, _ = d.DB.ExecContext(context.Background(), `INSERT INTO tool_calls(ts,key_id,remote_ip,tool,args_redacted,ok,error_code,latency_ms) VALUES(?,?,?,?,?,?,?,?)`,
				start.UnixMilli(), keyID, ip, name, redact(in), boolInt(code == ""), nullStr(code), time.Since(start).Milliseconds())
		}
		if code != "" {
			return toolErrorD(code, ed), zero, nil
		}
		return nil, out, nil
	})
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// New creates the MCP server with the tools of the current stage.
func New(d *Deps) *mcp.Server {
	ToolNames = nil
	s := mcp.NewServer(&mcp.Implementation{Name: "wa-mcp", Version: AppVersion}, &mcp.ServerOptions{
		Instructions: contract.ServerInstructions,
	})
	registerStatus(s, d)
	if d.DB != nil {
		registerStats(s, d)
		registerChats(s, d)
		registerContacts(s, d)
		registerMessages(s, d)
		registerSearch(s, d)
		registerMedia(s, d)
		registerBackfill(s, d)
		if d.ProfilePic != nil {
			registerProfilePic(s, d)
		}
		if d.Send != nil {
			registerSend(s, d)
		}
	}
	return s
}

// TokenInfo is what the authentication middleware puts in the context.
func TokenInfo(keyID string, scopes []string, ip string, exp time.Time) *mcpauth.TokenInfo {
	return &mcpauth.TokenInfo{UserID: keyID, Scopes: scopes, Expiration: exp, Extra: map[string]any{"ip": ip}}
}

// WithRequestDone records when the HTTP request behind this token ends (client gone). The go-sdk detaches the
// tool context from the request, on purpose: a send must not be interrupted halfway. Only waits look at this.
func WithRequestDone(ti *mcpauth.TokenInfo, done <-chan struct{}) *mcpauth.TokenInfo {
	ti.Extra["done"] = done
	return ti
}

func goneFrom(req *mcp.CallToolRequest) <-chan struct{} {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return nil
	}
	ch, _ := req.Extra.TokenInfo.Extra["done"].(<-chan struct{})
	return ch
}

type ctxGone struct{}

type ctxKeyID struct{}
type ctxIP struct{}

func ipFrom(ctx context.Context) string { v, _ := ctx.Value(ctxIP{}).(string); return v }

// keyIDFrom: key_id of the current call (put in the context by addTool).
func keyIDFrom(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyID{}).(string)
	return v
}
