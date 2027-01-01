// Package send — envio com guardas (§4.6, Etapa 4). ÚNICO caminho para enviar: as ferramentas MCP
// autenticadas (escopo `send`) chamam Service.Execute. Nenhuma mensagem recebida dispara envio.
//
// Pipeline (por ordem; falha → erro tipado + linha 'blocked' em send_audit):
//
//	kill switch → send.enabled → validação/tipo de destino → [allowlist] → idempotência → pausa do destinatário
//	→ destinatário novo (quota) → limites (janelas deslizantes sobre send_audit) → anti-repetição
//	→ número sem histórico: existe no WhatsApp? → auditoria 'pending' + outbox
//	→ fila serializada (intervalo mínimo + jitter) → envio → auditoria final ('sent'|'failed').
//
// Isentos de limites (mas auditados e sujeitos ao kill switch): self-chat e WA_MCP_SEND_EXEMPT_CHATS.
// A isenção de limites NÃO dispensa a allowlist de chats (approval.go, docs/ALLOWLIST.md).
package send

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"regexp"
	"strings"
	"sync"
	"time"
	"wa-mcp/internal/alert"

	"wa-mcp/internal/allowlist"
	"wa-mcp/internal/contract"
	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/logredact"
	"wa-mcp/internal/wa"
)

type Limits struct {
	PerChatPerMin  int `json:"per_chat_per_min"`
	PerChatPerHour int `json:"per_chat_per_hour"`
	GlobalPerHour  int `json:"global_per_hour"`
	GlobalPerDay   int `json:"global_per_day"`
	VoicePerHour   int `json:"voice_per_hour"`
	MediaPerHour   int `json:"media_per_hour"`
	ReactPerHour   int `json:"reactions_per_hour"`
	EditPerHour    int `json:"edits_per_hour"`
	ReadPerHour    int `json:"reads_per_hour"`
	NewPerDay      int `json:"new_recipients_per_day"`
	NewPerWeek     int `json:"new_recipients_per_week"`
	SameTextMax24h int `json:"same_text_max_recipients_24h"`
	MinGapMS       int `json:"min_gap_ms"`
	JitterMS       int `json:"jitter_ms"`
}

// DefaultLimits — opção A do dono (Q3) + valores por defeito da §4.6.
func DefaultLimits() Limits {
	return Limits{PerChatPerMin: 6, PerChatPerHour: 60, GlobalPerHour: 40, GlobalPerDay: 250, VoicePerHour: 10, MediaPerHour: 20,
		ReactPerHour: 30, EditPerHour: 20, ReadPerHour: 60, NewPerDay: 5, NewPerWeek: 15, SameTextMax24h: 2, MinGapMS: 3000, JitterMS: 2000}
}

type Config struct {
	Enabled       bool
	Limits        Limits
	ExemptSelf    bool
	ExemptChats   []string
	AllowMarkRead bool
	EditWindow    time.Duration
}

type Service struct {
	DB         *sql.DB
	KS         *killswitch.KS
	Client     wa.SendClient
	Cfg        Config
	Loc        *time.Location
	Log        *slog.Logger
	SaveRaw    func(ctx context.Context, ev wa.Event) error                    // grava o bruto da mensagem enviada e acorda a ingestão
	StoreMedia func(ctx context.Context, data []byte, mime, kind string) error // CAS (para não voltar a descarregar)
	OnHalt     func()                                                          // kill switch 'halt' → supervisor fecha o socket
	Now        func() time.Time
	Sleep      func(ctx context.Context, d time.Duration) error

	Allow       *allowlist.Engine // chat allowlist; nil or disabled = no authorization step
	ApprovalDir string            // frozen media of pending approvals (required for media when Allow is on)

	mu         sync.Mutex
	last       time.Time
	streak     failStreak
	recipients map[string]recipientFails
}

// Err — erro tipado (código §2.1) com detalhes opcionais (nunca conteúdo).
type Err struct {
	Code       string
	RetryAfter int
	Rule       string
	Extra      map[string]any // metadados extra para details (ex.: índice do participante inválido); nunca conteúdo
	Unsent     bool           // stopped by a guard: certainly nothing reached WhatsApp
	Approval   *Approval      // only with CodeApprovalRequired
	detail     string         // erro original já mascarado: só para a auditoria
}

func (e *Err) Error() string { return e.Code }

func E(code string) *Err { return &Err{Code: code} }

// Request — um envio (1 pedido → 1 destinatário).
type Request struct {
	Tool, KeyID, IP, ClientRequestID string
	DryRun                           bool
	To                               string // JID ou E.164 (nunca nome)
	Kind                             string // text|image|video|document|audio|ptt|sticker|reaction|edit|read
	Preview                          string // ≤ 80 car. (fica só na auditoria)
	Hash                             string // sha256 do conteúdo (auditoria + anti-repetição)
	RepeatCheck                      bool   // aplica anti-repetição (texto)
	ReqHash                          string // sha256 do pedido normalizado (idempotência)
	Bytes                            int64
	AllowNew                         bool                                            // só envios "novos" (texto/média) podem ir para destinatários novos
	TargetRef                        string                                          // reação/edição/leitura: ref da mensagem alvo
	Build                            func(chatJID, id string) (wa.OutMessage, error) `json:"-"`
	Read                             []ReadBatch                                     // mark_as_read: um lote por remetente
	NotAfter                         time.Time                                       // edits: end of the edit window (caps the life of a pending approval)

	approvalID string // set only by Confirm: this exact request was approved by the owner
	preflight  bool   // set only by Preflight: stop before staging or sending
}

type ReadBatch struct {
	SenderJID string
	IDs       []string
	TS        time.Time
}

type Quota struct {
	HourRemaining             int `json:"hour_remaining"`
	DayRemaining              int `json:"day_remaining"`
	NewRecipientsDayRemaining int `json:"new_recipients_day_remaining"`
}

type Result struct {
	OK            bool                `json:"ok"`
	DryRun        bool                `json:"dry_run,omitempty"`
	Ref           string              `json:"ref,omitempty"`
	MessageID     string              `json:"message_id,omitempty"`
	ChatJID       string              `json:"chat_jid"`
	TS            *contract.Timestamp `json:"ts,omitempty"`
	Status        string              `json:"status"` // sent|pending|would_send
	AuditID       int64               `json:"audit_id,omitempty"`
	Duplicate     bool                `json:"duplicate"`
	RecipientKind string              `json:"recipient_kind"`
	LimitExempt   string              `json:"limit_exempt,omitempty"`
	Quota         Quota               `json:"quota"`
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) sleep(ctx context.Context, d time.Duration) error {
	if s.Sleep != nil {
		return s.Sleep(ctx, d)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (s *Service) log() *slog.Logger {
	if s.Log != nil {
		return s.Log
	}
	return slog.Default()
}

// Hash utilitário (sha256 hex).
func Hash(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

var spaceRe = regexp.MustCompile(`\s+`)

// NormText: hash normalizado para a anti-repetição (minúsculas, espaços colapsados).
func NormText(t string) string {
	return Hash(strings.ToLower(strings.TrimSpace(spaceRe.ReplaceAllString(t, " "))))
}

func Preview(t string) string {
	r := []rune(strings.TrimSpace(spaceRe.ReplaceAllString(t, " ")))
	if len(r) > 80 {
		r = r[:80]
	}
	return string(r)
}

// ---------- destino ----------

type target struct {
	JID    string
	Group  bool
	Self   bool
	Known  bool
	Phone  string // E.164 por resolver (IsOnWhatsApp)
	ChatID int64
}

var (
	e164Re  = regexp.MustCompile(`^\+[1-9][0-9]{7,14}$`)
	pnRe    = regexp.MustCompile(`^[0-9]{5,20}@s\.whatsapp\.net$`)
	lidRe   = regexp.MustCompile(`^[0-9]{5,25}@lid$`)
	groupRe = regexp.MustCompile(`^[0-9]{5,25}(-[0-9]{5,15})?@g\.us$`)
)

// PhoneJID: telefone E.164 (+<cc><número>) ou só dígitos (com código do país) → JID PN, pela mesma regra
// e164Re dos envios. Não consulta o WhatsApp (IsOnWhatsApp) nem conta para quotas.
func PhoneJID(p string) (string, bool) {
	p = strings.TrimSpace(p)
	if p != "" && p[0] != '+' {
		p = "+" + p
	}
	if !e164Re.MatchString(p) {
		return "", false
	}
	return strings.TrimPrefix(p, "+") + "@s.whatsapp.net", true
}

func (s *Service) resolve(ctx context.Context, to string) (*target, *Err) {
	to = strings.TrimSpace(to)
	t := &target{}
	switch {
	case to == "":
		return nil, E("invalid_argument")
	case e164Re.MatchString(to):
		t.JID = strings.TrimPrefix(to, "+") + "@s.whatsapp.net"
	case strings.HasSuffix(to, "@broadcast"), strings.HasSuffix(to, "@newsletter"):
		return nil, E("recipient_not_allowed")
	case pnRe.MatchString(to):
		t.JID = to
	case lidRe.MatchString(to):
		t.JID = to
		var pn string
		if s.DB.QueryRowContext(ctx, `SELECT pn_jid FROM lid_pn_map WHERE lid_jid=? ORDER BY observed_ts DESC LIMIT 1`, to).Scan(&pn) == nil && pn != "" {
			t.JID = pn
		}
	case groupRe.MatchString(to):
		t.JID, t.Group = to, true
	default:
		return nil, E("invalid_argument") // nomes, JIDs com dispositivo, formatos desconhecidos
	}
	ownPN, ownLID := "", ""
	if s.Client != nil {
		ownPN, ownLID = s.Client.OwnJIDs()
	}
	if t.JID == ownPN || (ownLID != "" && t.JID == ownLID) {
		t.JID, t.Self, t.Known = ownPN, true, true
	}
	var typ string
	var denied, blocked int
	err := s.DB.QueryRowContext(ctx, `SELECT id, type, mcp_denied, send_blocked FROM chats WHERE jid=?`, t.JID).Scan(&t.ChatID, &typ, &denied, &blocked)
	switch {
	case err == nil:
		if denied == 1 {
			return t, E("chat_denied")
		}
		if blocked == 1 || (typ != "dm" && typ != "group") {
			return t, E("recipient_not_allowed")
		}
	case errors.Is(err, sql.ErrNoRows):
		if t.Group {
			return t, E("not_found") // só grupos onde o dono está (conhecidos do arquivo)
		}
	default:
		return t, E("internal")
	}
	if t.Group {
		t.Known = true
		return t, nil
	}
	if !t.Known {
		t.Known = s.isKnown(ctx, t)
	}
	// número sem histórico, em E.164 ou como JID: confirmar que existe antes de enviar (um LID já veio do WhatsApp)
	if user, ok := strings.CutSuffix(t.JID, "@s.whatsapp.net"); ok && !t.Known && !strings.HasSuffix(to, "@lid") {
		t.Phone = "+" + user
	}
	return t, nil
}

// isKnown: ≥ 1 mensagem no arquivo (entrada ou saída), na agenda, ou já enviado antes por nós.
func (s *Service) isKnown(ctx context.Context, t *target) bool {
	var one int
	if t.ChatID > 0 && s.DB.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE chat_id=? LIMIT 1`, t.ChatID).Scan(&one) == nil {
		return true
	}
	if s.DB.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE sender_jid=? LIMIT 1`, t.JID).Scan(&one) == nil {
		return true
	}
	if s.DB.QueryRowContext(ctx, `SELECT 1 FROM jids j JOIN contact_names n ON n.identity_id=j.identity_id AND n.source='address_book' WHERE j.jid=? LIMIT 1`, t.JID).Scan(&one) == nil {
		return true
	}
	return s.DB.QueryRowContext(ctx, `SELECT 1 FROM new_recipients WHERE jid=?`, t.JID).Scan(&one) == nil
}

func (s *Service) exemptOf(t *target) string {
	if t == nil {
		return ""
	}
	if t.Self && s.Cfg.ExemptSelf {
		return "self_chat"
	}
	for _, j := range s.Cfg.ExemptChats {
		if strings.TrimSpace(j) == t.JID {
			return "allowlist"
		}
	}
	return ""
}

// ---------- limites ----------

var msgKinds = `('text','image','video','document','audio','ptt','sticker')`

// globalCond: o que conta nos limites globais de envio (global_per_hour/day, quota). Ficam de fora as
// leituras (limite próprio) e as operações de gestão de grupos (content_kind group_*, limites próprios
// em GroupService) e as alterações ao próprio perfil (profile_*, limites em ProfileService). O detetor de rajadas (autoGuards) continua a contar tudo.
const globalCond = `content_kind != 'read' AND substr(content_kind,1,6) != 'group_' AND substr(content_kind,1,8) != 'profile_'`

func (s *Service) count(ctx context.Context, since time.Time, cond string, args ...any) (int, int64) {
	q := `SELECT COUNT(*), COALESCE(MIN(ts),0) FROM send_audit WHERE outcome='sent' AND limit_exempt IS NULL AND ts > ? AND ` + cond
	var n int
	var minTS int64
	_ = s.DB.QueryRowContext(ctx, q, append([]any{since.UnixMilli()}, args...)...).Scan(&n, &minTS)
	return n, minTS
}

func (s *Service) checkLimits(ctx context.Context, chat, kind string) *Err {
	L := s.Cfg.Limits
	now := s.now()
	type rule struct {
		name   string
		window time.Duration
		max    int
		cond   string
		args   []any
	}
	var rules []rule
	isMsg := strings.Contains(msgKinds, "'"+kind+"'")
	if isMsg {
		rules = append(rules,
			rule{"per_chat_per_min", time.Minute, L.PerChatPerMin, `to_jid=? AND content_kind IN ` + msgKinds, []any{chat}},
			rule{"per_chat_per_hour", time.Hour, L.PerChatPerHour, `to_jid=? AND content_kind IN ` + msgKinds, []any{chat}})
	}
	if kind != "read" {
		rules = append(rules,
			rule{"global_per_hour", time.Hour, L.GlobalPerHour, globalCond, nil},
			rule{"global_per_day", 24 * time.Hour, L.GlobalPerDay, globalCond, nil})
	}
	switch kind {
	case "ptt":
		rules = append(rules, rule{"voice_per_hour", time.Hour, L.VoicePerHour, `content_kind='ptt'`, nil})
	case "image", "video", "document", "audio", "sticker":
		rules = append(rules, rule{"media_per_hour", time.Hour, L.MediaPerHour, `content_kind IN ('image','video','document','audio','sticker')`, nil})
	case "reaction":
		rules = append(rules, rule{"reactions_per_hour", time.Hour, L.ReactPerHour, `content_kind='reaction'`, nil})
	case "edit":
		rules = append(rules, rule{"edits_per_hour", time.Hour, L.EditPerHour, `content_kind='edit'`, nil})
	case "read":
		rules = append(rules, rule{"reads_per_hour", time.Hour, L.ReadPerHour, `content_kind='read'`, nil})
	}
	for _, r := range rules {
		if r.max <= 0 {
			continue
		}
		n, minTS := s.count(ctx, now.Add(-r.window), r.cond, r.args...)
		if n >= r.max {
			ra := int(time.Until(time.UnixMilli(minTS).Add(r.window)).Seconds())
			if s.Now != nil {
				ra = int(time.UnixMilli(minTS).Add(r.window).Sub(now).Seconds())
			}
			if ra < 1 {
				ra = 1
			}
			return &Err{Code: "rate_limited", RetryAfter: ra, Rule: r.name}
		}
	}
	return nil
}

func (s *Service) newUsage(ctx context.Context) (day, week int) {
	now := s.now()
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM new_recipients WHERE first_sent_ts > ?`, now.Add(-24*time.Hour).UnixMilli()).Scan(&day)
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM new_recipients WHERE first_sent_ts > ?`, now.Add(-7*24*time.Hour).UnixMilli()).Scan(&week)
	return
}

func (s *Service) quota(ctx context.Context) Quota {
	now := s.now()
	L := s.Cfg.Limits
	h, _ := s.count(ctx, now.Add(-time.Hour), globalCond)
	d, _ := s.count(ctx, now.Add(-24*time.Hour), globalCond)
	nd, _ := s.newUsage(ctx)
	clamp := func(v int) int {
		if v < 0 {
			return 0
		}
		return v
	}
	return Quota{HourRemaining: clamp(L.GlobalPerHour - h), DayRemaining: clamp(L.GlobalPerDay - d), NewRecipientsDayRemaining: clamp(L.NewPerDay - nd)}
}

// ---------- auditoria ----------

type audit struct {
	r             *Request
	to, rk, exmpt string
	auth          string // auto|approved; "" = allowlist off or not authorized
}

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *Service) insertAudit(ctx context.Context, a audit, outcome, reason string, latency int64) int64 {
	if a.to == "" {
		a.to = "invalid"
	}
	if a.rk == "" {
		a.rk = "known"
	}
	r := a.r
	res, err := s.DB.ExecContext(ctx, `INSERT INTO send_audit(ts,key_id,remote_ip,tool,to_jid,recipient_kind,content_kind,content_preview,content_sha256,bytes,outcome,block_reason,client_request_id,latency_ms,limit_exempt,auth_mode,approval_id)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, s.now().UnixMilli(), r.KeyID, nz(r.IP), r.Tool, truncate(a.to, 64), a.rk, r.Kind, nz(r.Preview), nz(r.Hash),
		r.Bytes, outcome, nz(reason), nz(r.ClientRequestID), latency, nz(a.exmpt), nz(a.auth), nz(r.approvalID))
	if err != nil {
		s.log().Error("send_audit", "err", err)
		return 0
	}
	id, _ := res.LastInsertId()
	return id
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---------- kill switch automático ----------

func (s *Service) autoGuards(ctx context.Context, lastCode string) {
	now := s.now()
	L := s.Cfg.Limits
	if s.KS == nil {
		return
	}
	var burst int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM send_audit WHERE ts > ? AND limit_exempt IS NULL AND content_kind != 'read'`, now.Add(-10*time.Minute).UnixMilli()).Scan(&burst)
	if L.GlobalPerHour > 0 && burst > 2*L.GlobalPerHour {
		s.engage(ctx, "read_only", "rajada anómala de pedidos de envio (> 2× o limite horário em 10 min)", "auto:burst")
	}
	if lastCode == "new_recipient_blocked" {
		var n int
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM send_audit WHERE ts > ? AND outcome='blocked' AND block_reason='new_recipient_blocked'`, now.Add(-time.Hour).UnixMilli()).Scan(&n)
		if n >= 10 {
			s.engage(ctx, "read_only", "tentativas repetidas para destinatários novos acima da quota", "auto:new_recipients")
		} else if n >= 5 {
			alert.Raise("AVISO", "new_recipient_blocks", "≥ 5 envios bloqueados por destinatário novo na última hora", "n", n)
		}
	}
}

func (s *Service) engage(ctx context.Context, mode, reason, by string) bool {
	st, err := s.KS.Engage(ctx, mode, reason, by)
	if err != nil {
		s.log().Error("kill switch automático não gravado", "by", by, "err", err)
		return false
	}
	alert.Raise("CRÍTICO", "kill_switch_auto", "kill switch ativado automaticamente ("+st.State+")", "by", by)
	if st.State == "halt" && s.OnHalt != nil {
		s.OnHalt()
	}
	return true
}

// ---------- pipeline ----------

// Preflight aplica as guardas de Execute sem preparar aprovação nem enviar, para pedidos cujo conteúdo é caro de gerar.
// Um bloqueio é auditado como em Execute. done = pedido repetido (idempotência): res é a resposta final.
// Não reserva nada: o envio tem de passar depois por Execute, que volta a verificar tudo.
func (s *Service) Preflight(ctx context.Context, r Request) (res Result, done bool, e *Err) {
	r.preflight = true
	res, e = s.Execute(ctx, r)
	return res, res.Duplicate || res.DryRun, e
}

// Execute aplica as guardas e envia. Serializado: um envio de cada vez (limites exatos sob concorrência).
func (s *Service) Execute(ctx context.Context, r Request) (Result, *Err) {
	s.mu.Lock()
	defer s.mu.Unlock()
	start := s.now()
	a := audit{r: &r, to: strings.TrimSpace(r.To)}
	if strings.HasSuffix(a.to, "@g.us") {
		a.rk = "group"
	}
	block := func(e *Err) (Result, *Err) {
		e.Unsent = true
		if !r.DryRun {
			ctx := context.WithoutCancel(ctx) // auditar mesmo que o cliente desista
			reason := e.Code
			if e.Rule != "" {
				reason += ":" + e.Rule
			}
			if e.detail != "" {
				reason += ": " + e.detail
			}
			s.insertAudit(ctx, a, "blocked", reason, s.now().Sub(start).Milliseconds())
			s.autoGuards(ctx, e.Code)
		}
		return Result{}, e
	}
	// 2. kill switch (aplica-se a todos, isentos incluídos)
	if s.KS != nil {
		ks, err := s.KS.Get(ctx)
		if err != nil {
			return block(E("internal"))
		}
		if ks.State != "off" {
			return block(E("kill_switch_active"))
		}
	}
	// 3. configuração
	if !s.Cfg.Enabled {
		return block(E("disabled"))
	}
	if r.Kind == "read" && !s.Cfg.AllowMarkRead {
		return block(E("disabled"))
	}
	// 4–5. validação e tipo de destino
	t, e := s.resolve(ctx, r.To)
	if t != nil && t.JID != "" {
		a.to = t.JID
	}
	if e != nil {
		return block(e)
	}
	a.exmpt = s.exemptOf(t)
	switch {
	case t.Group:
		a.rk = "group"
	case t.Known:
		a.rk = "known"
	default:
		a.rk = "new"
	}
	// 5b. chat allowlist (before idempotency: a chat that left the list gets nothing back). Dry runs are checked too.
	needsApproval, label := false, ""
	if s.Allow.On() {
		d := s.check(ctx, t.JID)
		if e := levelErr(d.Level, r.Kind == "read"); e != nil {
			return block(e)
		}
		needsApproval, label = d.Level == allowlist.Read && r.approvalID == "", d.Label
		a.auth = authMode(r.approvalID)
	}
	// 6. idempotência
	if r.ClientRequestID != "" {
		if res, e, found := s.previous(ctx, &r, t); found {
			if e != nil {
				return block(e)
			}
			return res, nil
		}
	}
	// 6b. destinatário que acabou de falhar várias vezes: pausa só para ele
	to := t.JID // chave das contagens: o destino pedido, antes de o WhatsApp o resolver
	if !t.Self {
		if e := s.inCooldown(to); e != nil {
			return block(e)
		}
	}
	// 7–8. destinatário novo: sem confirmação, só quota
	if !t.Known {
		if !r.AllowNew {
			return block(E("not_found"))
		}
		day, week := s.newUsage(ctx)
		if day >= s.Cfg.Limits.NewPerDay || week >= s.Cfg.Limits.NewPerWeek {
			return block(E("new_recipient_blocked"))
		}
	}
	// 8b. level `read`: freeze the action and wait for the owner. Limits apply when it is confirmed.
	if needsApproval && !r.DryRun {
		if r.preflight {
			return Result{}, s.stagedBefore(ctx, r.KeyID, r.ClientRequestID, r.ReqHash)
		}
		return Result{}, s.stageSend(ctx, r, t.JID, label)
	}
	// 9–10. limites e anti-repetição (isentos saltam, mas ficam auditados)
	if a.exmpt == "" {
		if e := s.checkLimits(ctx, t.JID, r.Kind); e != nil {
			return block(e)
		}
		if r.RepeatCheck && r.Hash != "" && s.Cfg.Limits.SameTextMax24h > 0 {
			var n int
			// profile_* fica de fora: o nome/recado da própria conta usa o mesmo Hash, mas não é uma mensagem enviada
			_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(DISTINCT to_jid) FROM send_audit WHERE outcome='sent' AND limit_exempt IS NULL AND content_sha256=? AND to_jid != ? AND ts > ? AND substr(content_kind,1,8) != 'profile_'`,
				r.Hash, t.JID, s.now().Add(-24*time.Hour).UnixMilli()).Scan(&n)
			if n >= s.Cfg.Limits.SameTextMax24h {
				return block(&Err{Code: "rate_limited", Rule: "same_text", RetryAfter: 3600})
			}
		}
	}
	if r.DryRun {
		return Result{OK: true, DryRun: true, ChatJID: t.JID, Status: "would_send", RecipientKind: a.rk, LimitExempt: a.exmpt, Quota: s.quota(ctx)}, nil
	}
	if s.Client == nil || !s.Client.IsConnected() {
		return block(E("not_connected"))
	}
	if r.preflight {
		return Result{OK: true, ChatJID: t.JID, Status: "pending", RecipientKind: a.rk, LimitExempt: a.exmpt}, nil
	}
	// telefone novo: resolver no WhatsApp (conta para a quota quando enviado)
	if t.Phone != "" {
		lctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		jid, ok, err := s.Client.ResolvePhone(lctx, t.Phone)
		cancel()
		if err != nil { // nada foi enviado, mas a falha conta como a de um envio
			f := classifyFailure(err)
			s.log().Warn("consulta do número falhou; nada foi enviado", append([]any{"tool", r.Tool, "to", logredact.Redact(to)}, f.logAttrs()...)...)
			s.noteSendFailure(context.WithoutCancel(ctx), to, f)
			e := f.toolErr()
			e.detail = f.detail()
			return block(e)
		}
		if !ok { // resposta normal do servidor: não conta para o kill switch
			s.noteRecipientFailure(to)
			return block(&Err{Code: CodeRecipientUnavailable, Extra: map[string]any{"reason": wa.ReasonNotOnWhatsApp}, detail: "tipo=" + wa.ReasonNotOnWhatsApp})
		}
		if jid != t.JID { // outra forma do número (ou LID): valem a lista de exclusão e os bloqueios desse chat
			t2, e := s.resolve(ctx, jid)
			if e != nil {
				return block(e)
			}
			if t2.Known && !t2.Group {
				a.rk = "known"
			}
			t, jid = t2, t2.JID
		}
		if s.Allow.On() && jid != to { // the server may answer with another form of the number: check what will be used
			d := s.check(ctx, jid)
			if e := levelErr(d.Level, false); e != nil {
				return block(e)
			}
			if d.Level == allowlist.Read && r.approvalID == "" {
				return Result{}, s.stageSend(ctx, r, jid, d.Label)
			}
		}
		a.to = jid
	}
	// 11. auditoria 'pending' + outbox (antes de enviar: rasto se o processo morrer)
	waID := ""
	if r.Build != nil {
		waID = s.Client.NewMessageID()
	}
	auditID := s.insertAudit(ctx, a, "pending", "", 0)
	var outboxID int64
	if res, err := s.DB.ExecContext(ctx, `INSERT INTO outbox(client_request_id,key_id,tool,to_jid,request_sha256,state,wa_message_id,created_ts,updated_ts) VALUES(?,?,?,?,?,'sending',?,?,?)`,
		nz(r.ClientRequestID), r.KeyID, r.Tool, t.JID, r.ReqHash, nz(waID), s.now().UnixMilli(), s.now().UnixMilli()); err == nil {
		outboxID, _ = res.LastInsertId()
		_, _ = s.DB.ExecContext(ctx, `UPDATE send_audit SET outbox_id=? WHERE id=?`, outboxID, auditID)
	}
	// 12. fila serializada + intervalo mínimo com jitter (humanização)
	gap := time.Duration(s.Cfg.Limits.MinGapMS) * time.Millisecond
	if s.Cfg.Limits.JitterMS > 0 {
		gap += time.Duration(rand.Intn(s.Cfg.Limits.JitterMS)) * time.Millisecond
	}
	if wait := s.last.Add(gap).Sub(s.now()); wait > 0 && !s.last.IsZero() {
		if err := s.sleep(ctx, wait); err != nil {
			s.finish(ctx, auditID, outboxID, "failed", "cancelled", nil, start)
			return Result{}, E("internal")
		}
	}
	// a fila pode ter esperado: o kill switch é verificado outra vez imediatamente antes de enviar
	if s.KS != nil {
		if ks, _ := s.KS.Get(ctx); ks.State != "off" {
			s.finish(ctx, auditID, outboxID, "blocked", "kill_switch_active", nil, start)
			return Result{}, E("kill_switch_active")
		}
	}
	if !s.stillAllowed(ctx, r.approvalID, []string{t.JID}) {
		s.finish(ctx, auditID, outboxID, "blocked", codeNotAuthorized, nil, start)
		return Result{}, E(codeNotAuthorized)
	}
	// 13. envio
	sctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	res := Result{OK: true, ChatJID: t.JID, Status: "sent", AuditID: auditID, RecipientKind: a.rk, LimitExempt: a.exmpt, Ref: r.TargetRef}
	var sendErr error
	var sent wa.SentMessage
	var out wa.OutMessage
	if r.Build != nil {
		out, sendErr = r.Build(t.JID, waID)
		if sendErr == nil {
			out.ChatJID, out.ID = t.JID, waID
			sent, sendErr = s.Client.Send(sctx, out)
		}
	} else {
		for _, b := range r.Read {
			if sendErr = s.Client.MarkRead(sctx, t.JID, b.SenderJID, b.IDs, b.TS); sendErr != nil {
				break
			}
		}
	}
	s.last = s.now()
	if sendErr != nil {
		fctx := context.WithoutCancel(ctx) // a falha fica registada mesmo que o cliente desista
		f := classifyFailure(sendErr, privateTexts(out)...)
		s.log().Warn("envio falhou", append([]any{"tool", r.Tool, "audit_id", auditID, "to", logredact.Redact(t.JID)}, f.logAttrs()...)...)
		s.finish(fctx, auditID, outboxID, "failed", f.auditReason(), nil, start)
		s.noteSendFailure(fctx, to, f)
		return Result{}, f.toolErr()
	}
	s.noteSuccess(to)
	if !t.Known {
		_, _ = s.DB.ExecContext(ctx, `INSERT OR IGNORE INTO new_recipients(jid, first_sent_ts, first_sent_by) VALUES(?,?,?)`, t.JID, s.now().UnixMilli(), r.KeyID)
	}
	var msgRowID *int64
	if r.Build != nil {
		res.MessageID = sent.ID
		ts := contract.TS(sent.TS.UnixMilli(), s.Loc)
		res.TS = &ts
		if out.Media != nil && s.StoreMedia != nil {
			if err := s.StoreMedia(ctx, out.Media.Data, out.Media.Mime, out.Kind); err != nil {
				s.log().Warn("CAS da média enviada", "err", err)
			}
		}
		if s.SaveRaw != nil {
			if err := s.SaveRaw(ctx, sent.Raw); err != nil {
				s.log().Error("bruto da mensagem enviada", "err", err)
			}
		}
		if r.Kind != "reaction" && r.Kind != "edit" {
			if id := s.waitMessage(ctx, t.JID, sent.ID); id > 0 {
				msgRowID = &id
				res.Ref = fmt.Sprintf("m_%d", id)
			}
		}
		_, _ = s.DB.ExecContext(ctx, `UPDATE outbox SET wa_message_id=? WHERE id=?`, sent.ID, outboxID)
	} else {
		ts := contract.TS(s.now().UnixMilli(), s.Loc)
		res.TS = &ts
	}
	s.finish(ctx, auditID, outboxID, "sent", "", msgRowID, start)
	s.autoGuards(ctx, "")
	res.Quota = s.quota(ctx)
	return res, nil
}

// finish: reason é "código" ou "código: detalhe"; o outbox guarda só o código (repetições idempotentes).
func (s *Service) finish(ctx context.Context, auditID, outboxID int64, outcome, reason string, msgID *int64, start time.Time) {
	lat := s.now().Sub(start).Milliseconds()
	var mid any
	if msgID != nil {
		mid = *msgID
	}
	_, _ = s.DB.ExecContext(ctx, `UPDATE send_audit SET outcome=?, block_reason=?, message_id=?, latency_ms=? WHERE id=?`, outcome, nz(reason), mid, lat, auditID)
	if outboxID > 0 {
		code, _, _ := strings.Cut(reason, ": ")
		_, _ = s.DB.ExecContext(ctx, `UPDATE outbox SET state=?, error_code=?, message_id=?, updated_ts=? WHERE id=?`, outcome, nz(code), mid, s.now().UnixMilli(), outboxID)
	}
}

// waitMessage espera (≤ 3 s) que a ingestão grave a mensagem enviada, para devolver o ref.
func (s *Service) waitMessage(ctx context.Context, chat, waID string) int64 {
	for i := 0; i < 30; i++ {
		var id int64
		err := s.DB.QueryRowContext(ctx, `SELECT m.id FROM messages m JOIN chats c ON c.id=m.chat_id WHERE m.wa_message_id=? AND m.from_me=1 AND c.jid=? LIMIT 1`, waID, chat).Scan(&id)
		if err == nil {
			return id
		}
		if s.Sleep != nil { // testes: sem espera real
			return 0
		}
		time.Sleep(100 * time.Millisecond)
	}
	return 0
}

// previous: idempotência por (key_id, client_request_id).
func (s *Service) previous(ctx context.Context, r *Request, t *target) (Result, *Err, bool) {
	var sha, state string
	var waID, errCode sql.NullString
	var msgID sql.NullInt64
	var toJID string
	err := s.DB.QueryRowContext(ctx, `SELECT request_sha256, state, wa_message_id, message_id, to_jid, error_code FROM outbox WHERE key_id=? AND client_request_id=?`,
		r.KeyID, r.ClientRequestID).Scan(&sha, &state, &waID, &msgID, &toJID, &errCode)
	if err != nil {
		return Result{}, nil, false
	}
	if sha != r.ReqHash {
		return Result{}, &Err{Code: "duplicate_request"}, true
	}
	res := Result{OK: true, Duplicate: true, ChatJID: toJID, MessageID: waID.String, Ref: r.TargetRef, Quota: s.quota(ctx)}
	if msgID.Valid {
		res.Ref = fmt.Sprintf("m_%d", msgID.Int64)
	}
	switch state {
	case "sent":
		res.Status = "sent"
	case "pending", "sending":
		res.Status = "pending"
	default: // falhou antes: devolve a mesma falha (não reenvia com o mesmo ID)
		code := "internal"
		if errCode.String == "not_connected" || errCode.String == CodeRecipientUnavailable {
			code = errCode.String
		}
		return Result{}, &Err{Code: code}, true
	}
	return res, nil, true
}

func classify(err error) string {
	m := strings.ToLower(err.Error())
	switch {
	case errors.Is(err, context.DeadlineExceeded) || strings.Contains(m, "timed out") || strings.Contains(m, "timeout"):
		return "timeout"
	case strings.Contains(m, "not connected") || strings.Contains(m, "websocket not connected") || strings.Contains(m, "not logged in"):
		return "not_connected"
	default:
		return "server_error"
	}
}

// Recover: no arranque, envios que ficaram a meio (kill -9) passam a 'failed: interrupted'.
// NUNCA são reenviados automaticamente (pode já ter chegado ao destinatário).
func (s *Service) Recover(ctx context.Context) (int64, error) {
	now := time.Now().UnixMilli()
	r, err := s.DB.ExecContext(ctx, `UPDATE outbox SET state='failed', error_code='interrupted', updated_ts=? WHERE state IN ('pending','sending')`, now)
	if err != nil {
		return 0, err
	}
	n, _ := r.RowsAffected()
	_, err = s.DB.ExecContext(ctx, `UPDATE send_audit SET outcome='failed', block_reason='interrupted' WHERE outcome='pending'`)
	return n, err
}

// QuotaReport — get_send_quota.
type QuotaReport struct {
	Limits      Limits            `json:"limits"`
	Usage       map[string]int    `json:"usage"`
	Resets      map[string]any    `json:"resets"`
	Exempt      []string          `json:"exempt"`
	SendEnabled bool              `json:"send_enabled"`
	Groups      *GroupQuotaReport `json:"groups,omitempty"` // gestão de grupos (limites próprios); nil se não configurada
}

func (s *Service) Report(ctx context.Context) QuotaReport {
	now := s.now()
	u := map[string]int{}
	h, hMin := s.count(ctx, now.Add(-time.Hour), globalCond)
	d, dMin := s.count(ctx, now.Add(-24*time.Hour), globalCond)
	u["global_per_hour"], u["global_per_day"] = h, d
	u["voice_per_hour"], _ = s.count(ctx, now.Add(-time.Hour), `content_kind='ptt'`)
	u["media_per_hour"], _ = s.count(ctx, now.Add(-time.Hour), `content_kind IN ('image','video','document','audio','sticker')`)
	u["reactions_per_hour"], _ = s.count(ctx, now.Add(-time.Hour), `content_kind='reaction'`)
	u["edits_per_hour"], _ = s.count(ctx, now.Add(-time.Hour), `content_kind='edit'`)
	u["reads_per_hour"], _ = s.count(ctx, now.Add(-time.Hour), `content_kind='read'`)
	var maxChat int
	_ = s.DB.QueryRowContext(ctx, `SELECT COALESCE(MAX(n),0) FROM (SELECT COUNT(*) n FROM send_audit WHERE outcome='sent' AND limit_exempt IS NULL AND ts > ? AND content_kind IN `+msgKinds+` GROUP BY to_jid)`,
		now.Add(-time.Minute).UnixMilli()).Scan(&maxChat)
	u["per_chat_per_min_max"] = maxChat
	u["new_recipients_per_day"], u["new_recipients_per_week"] = s.newUsage(ctx)
	resets := map[string]any{}
	if h > 0 {
		resets["hour_at"] = contract.TS(hMin+3600_000, s.Loc)
	}
	if d > 0 {
		resets["day_at"] = contract.TS(dMin+24*3600_000, s.Loc)
	}
	ex := []string{}
	if s.Cfg.ExemptSelf {
		ex = append(ex, "self_chat")
	}
	ex = append(ex, s.Cfg.ExemptChats...)
	return QuotaReport{Limits: s.Cfg.Limits, Usage: u, Resets: resets, Exempt: ex, SendEnabled: s.Cfg.Enabled}
}
