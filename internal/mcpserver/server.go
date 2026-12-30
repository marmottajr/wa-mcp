// Package mcpserver: servidor MCP (go-sdk, streamable HTTP stateless) e registo das ferramentas.
// Regras: descrições FIXAS (nunca interpolam dados) e sempre com contract.UntrustedNotice;
// cada chamada passa pela verificação de escopo e fica em tool_calls (argumentos redigidos).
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

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/contract"
	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/profilepic"
	"wa-mcp/internal/send"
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
	Transcribe     func() // acorda o worker de transcrição (nil = transcrição desligada)
	Backfill       func(ctx context.Context, chatJID string, count int) (anchorRef string, code string)
	Send           *SendDeps         // Etapa 4 (nil = ferramentas de envio não registadas)
	Allow          *allowlist.Engine // chat allowlist; nil/disabled = tools and schemas exactly as without it
	// get_profile_picture (escopo read; nil = ferramenta não registada, ex. modo stub)
	ProfilePic *profilepic.Service
	// Etapa 5 (operação)
	Alerts        *alert.Hub
	MediaDir      string
	DBDir         string
	BackupMaxAgeH int // alerta se o último backup do banco tiver mais horas (0 = 30)
}

// ToolNames regista os nomes expostos (usado nos testes de contrato).
var ToolNames []string

// errDetail: detalhes opcionais do erro (retry_after_s, details) postos pelo handler via setErr.
type errDetail struct {
	retry   int
	details any
	pending *send.Approval // set with code approval_required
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

// redact: só nomes de argumentos e valores curtos; nunca texto de mensagens/base64, também em objetos aninhados
// (ex.: source.base64). De um URL fica só a parte antes de «?», que pode trazer uma assinatura.
func redact(in any) string {
	b, _ := json.Marshal(in)
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return "{}"
	}
	redactMap(m)
	out, _ := json.Marshal(m)
	return string(out)
}

func redactMap(m map[string]any) {
	for k, v := range m {
		if sub, ok := v.(map[string]any); ok {
			redactMap(sub)
		} else if s, ok := v.(string); ok {
			lk := strings.ToLower(k)
			if strings.Contains(lk, "text") || strings.Contains(lk, "caption") || strings.Contains(lk, "base64") || strings.Contains(lk, "reason") || lk == "query" ||
				lk == "name" || lk == "description" {
				m[k] = fmt.Sprintf("<%d chars>", len([]rune(s)))
				continue
			}
			if lk == "url" {
				s, _, _ = strings.Cut(s, "?")
			}
			m[k] = s[:min(len(s), 120)]
		}
	}
}

// addTool envolve o handler com escopo + auditoria + descrição fixa com aviso. scope pode ter alternativas ("send|groups").
// Com a allowlist de chats ligada, uma ferramenta por classificar em toolClasses recusa sempre (allowlist_policy.go).
func addTool[In, Out any](s *mcp.Server, d *Deps, name, desc, scope string, h func(context.Context, In) (Out, string)) {
	ToolNames = append(ToolNames, name)
	t := &mcp.Tool{Name: name, Description: desc + " " + contract.UntrustedNotice}
	class := toolClasses[name]
	run := func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, Out, error) {
		start := time.Now()
		var zero Out
		keyID, ip, scopes := keyFrom(req)
		code := ""
		ed := &errDetail{}
		var out Out
		if !hasAny(scopes, scope) {
			code = "forbidden"
		} else if d.Allow.On() && class == classUnknown {
			code = "chat_not_authorized"
		} else {
			hctx := context.WithValue(context.WithValue(ctx, ctxKeyID{}, keyID), ctxErrKey{}, ed)
			hctx = context.WithValue(hctx, ctxScopes{}, scopes)
			out, code = h(context.WithValue(hctx, ctxIP{}, ip), in)
		}
		if d.DB != nil {
			_, _ = d.DB.ExecContext(context.Background(), `INSERT INTO tool_calls(ts,key_id,remote_ip,tool,args_redacted,ok,error_code,latency_ms) VALUES(?,?,?,?,?,?,?,?)`,
				start.UnixMilli(), keyID, ip, name, redact(in), boolInt(code == "" || ed.pending != nil), nullStr(code), time.Since(start).Milliseconds())
		}
		if box, ok := ctx.Value(ctxPending{}).(*pendingBox); ok && ed.pending != nil {
			box.out = d.approvalOut(ed.pending)
			return nil, zero, nil
		}
		if code != "" {
			return toolErrorD(code, ed), zero, nil
		}
		return nil, out, nil
	}
	if d.Allow.On() && class == classWrite && !ownAccountTools[name] {
		addApprovalTool(s, d, t, run)
		return
	}
	mcp.AddTool(s, t, run)
}

func hasAny(scopes []string, alternatives string) bool {
	for _, a := range strings.Split(alternatives, "|") {
		if has(scopes, a) {
			return true
		}
	}
	return false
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

// New cria o servidor MCP com as ferramentas da etapa atual.
func New(d *Deps) *mcp.Server {
	ToolNames = nil
	s := mcp.NewServer(&mcp.Implementation{Name: "wa-mcp", Version: AppVersion}, &mcp.ServerOptions{
		Instructions: instructions(d),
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
		if d.Allow.On() {
			registerAllowlist(s, d)
		}
	}
	return s
}

// TokenInfo é o que o middleware de autenticação coloca no contexto.
func TokenInfo(keyID string, scopes []string, ip string, exp time.Time) *mcpauth.TokenInfo {
	return &mcpauth.TokenInfo{UserID: keyID, Scopes: scopes, Expiration: exp, Extra: map[string]any{"ip": ip}}
}

type ctxKeyID struct{}
type ctxIP struct{}
type ctxScopes struct{}

func ipFrom(ctx context.Context) string { v, _ := ctx.Value(ctxIP{}).(string); return v }

// keyIDFrom: key_id da chamada atual (posto no contexto por addTool).
func keyIDFrom(ctx context.Context) string {
	v, _ := ctx.Value(ctxKeyID{}).(string)
	return v
}
