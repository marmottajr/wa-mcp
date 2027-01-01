package send

// Perfil da PRÓPRIA conta (escopo MCP `profile`): foto, nome (push name) e recado (about).
// Nenhum pedido aceita um alvo: as chamadas ao WhatsApp aplicam-se sempre à conta ligada. A foto usa o mesmo
// processamento (ProcessProfilePhoto) e a mesma chamada (SetOwnProfilePhoto) da CLI local `wa-mcp profile-photo`.
//
// Pipeline (por ordem; falha → erro tipado + linha 'blocked' em send_audit, exceto em dry_run):
//
//	kill switch → send.enabled → validação → limites próprios → [dry_run: fim] → ligação → kill switch outra vez →
//	auditoria 'pending' → chamada ao WhatsApp → auditoria final ('sent'|'failed').
//
// A allowlist de chats não se aplica (não há chat de destino). Falhas não contam para o kill switch automático de
// «3 falhas de envio seguidas»: não são mensagens.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"wa-mcp/internal/wa"
)

// Tipos de operação (send_audit.content_kind).
const (
	ProfileKindPhoto  = "profile_set_photo"
	ProfileKindName   = "profile_set_name"
	ProfileKindStatus = "profile_set_status"
)

const (
	MaxProfileNameRunes   = 25       // limite do nome nas apps oficiais
	MaxProfileStatusRunes = 139      // limite do recado nas apps oficiais
	ProfilePhotoMaxBytes  = 20 << 20 // bytes da imagem de entrada (também na CLI); píxeis: limites de group_photo.go
)

// ProfileLimits — alterações reais, somando foto, nome e recado.
type ProfileLimits struct {
	PerHour int
	PerDay  int
}

func DefaultProfileLimits() ProfileLimits { return ProfileLimits{PerHour: 5, PerDay: 10} }

type ProfileService struct {
	Svc    *Service // DB, kill switch, fila, auditoria, relógio
	Client wa.OwnProfileAdminClient
	Limits ProfileLimits // zero = DefaultProfileLimits
}

type ProfileRequest struct {
	Tool, KeyID, IP string
	DryRun          bool
	Kind            string // ProfileKind*
	Text            string // nome ou recado
	Photo           []byte // imagem original (nunca registada nem guardada)
	PhotoMime       string // mime declarado; vazio = só conta o conteúdo real
}

type ProfileQuota struct {
	HourRemaining int `json:"hour_remaining"`
	DayRemaining  int `json:"day_remaining"`
}

type ProfileResult struct {
	OK        bool            `json:"ok"`
	DryRun    bool            `json:"dry_run,omitempty"`
	Action    string          `json:"action"`
	Status    string          `json:"status" jsonschema:"done|would_apply"`
	PictureID string          `json:"picture_id,omitempty" jsonschema:"set_profile_photo: id da nova foto"`
	Image     *GroupImageInfo `json:"image,omitempty" jsonschema:"set_profile_photo: a imagem processada (JPEG quadrado) que foi/seria enviada"`
	Announced *bool           `json:"announced,omitempty" jsonschema:"set_profile_name: false = o nome mudou e ficou guardado, mas o anúncio imediato (presença) falhou"`
	AuditID   int64           `json:"audit_id,omitempty"`
	Quota     ProfileQuota    `json:"quota" jsonschema:"alterações de perfil ainda permitidas (foto + nome + recado)"`
}

// validProfileText: 1 a max caracteres, com pelo menos um visível e sem caracteres de controlo (newline = aceita \n).
func validProfileText(t string, max int, newline bool) bool {
	visible := false
	for _, c := range t {
		if c == '\n' && newline {
			continue
		}
		if unicode.IsControl(c) || unicode.In(c, unicode.Zl, unicode.Zp) {
			return false
		}
		visible = visible || unicode.In(c, unicode.L, unicode.N, unicode.P, unicode.S)
	}
	return visible && len([]rune(t)) <= max
}

// ---------- limites ----------

const profileCond = `content_kind IN ('` + ProfileKindPhoto + `','` + ProfileKindName + `','` + ProfileKindStatus + `')`

// used conta o que chegou a ser pedido ao WhatsApp, falhas incluídas: um timeout pode ter mudado o perfil.
func (p *ProfileService) used(ctx context.Context, window time.Duration) (n int, oldest int64, err error) {
	err = p.Svc.DB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MIN(ts),0) FROM send_audit WHERE outcome != 'blocked' AND ts > ? AND `+profileCond,
		p.Svc.now().Add(-window).UnixMilli()).Scan(&n, &oldest)
	return
}

// checkLimits devolve também o que resta antes desta operação.
func (p *ProfileService) checkLimits(ctx context.Context) (ProfileQuota, *Err) {
	L := p.Limits
	if L == (ProfileLimits{}) {
		L = DefaultProfileLimits()
	}
	var left [2]int
	for i, r := range []struct {
		name   string
		window time.Duration
		max    int
	}{{"profile_per_hour", time.Hour, L.PerHour}, {"profile_per_day", 24 * time.Hour, L.PerDay}} {
		n, oldest, err := p.used(ctx, r.window)
		if err != nil {
			return ProfileQuota{}, E("internal")
		}
		if n >= r.max {
			ra := int(r.window.Seconds())
			if oldest > 0 {
				ra = max(1, int(time.UnixMilli(oldest).Add(r.window).Sub(p.Svc.now()).Seconds()))
			}
			return ProfileQuota{}, &Err{Code: "rate_limited", RetryAfter: ra, Rule: r.name}
		}
		left[i] = r.max - n
	}
	return ProfileQuota{HourRemaining: left[0], DayRemaining: left[1]}, nil
}

// ---------- erros ----------

func profileErrCode(err error) string {
	switch {
	case errors.Is(err, wa.ErrProfilePicInvalidImage):
		return "invalid_image"
	case errors.Is(err, wa.ErrProfileRejected):
		return "rejected"
	case errors.Is(err, wa.ErrProfilePicNotConnected):
		return "not_connected"
	}
	return classify(err) // timeout | not_connected | server_error
}

func profileToolErr(code string) *Err {
	switch code {
	case "invalid_image":
		return errRule("invalid_argument", "invalid_image", nil)
	case "rejected":
		return errRule("invalid_argument", "rejected_by_whatsapp", nil)
	case "not_connected":
		return E("not_connected")
	case "timeout":
		return errRule("internal", "timeout", map[string]any{"may_have_changed": true})
	}
	return errRule("internal", "whatsapp_error", nil)
}

// ---------- pipeline ----------

// Execute aplica as guardas e altera o perfil da conta ligada. Serializado com os envios (mesmo mutex de Service).
func (p *ProfileService) Execute(ctx context.Context, r ProfileRequest) (ProfileResult, *Err) {
	s := p.Svc
	s.mu.Lock()
	defer s.mu.Unlock()
	start := s.now()
	own := ""
	if p.Client != nil {
		own, _ = p.Client.OwnJIDs()
	}
	req := Request{Tool: r.Tool, KeyID: r.KeyID, IP: r.IP, Kind: r.Kind}
	a := audit{r: &req, to: own, rk: "known"}
	if own == "" {
		a.to = "self"
	}
	block := func(e *Err) (ProfileResult, *Err) {
		e.Unsent = true
		if !r.DryRun {
			reason := e.Code
			if e.Rule != "" {
				reason += ":" + e.Rule
			}
			s.insertAudit(ctx, a, "blocked", reason, s.now().Sub(start).Milliseconds())
			s.autoGuards(ctx, e.Code)
		}
		return ProfileResult{}, e
	}
	killed := func() *Err {
		if s.KS == nil {
			return nil
		}
		ks, err := s.KS.Get(ctx)
		if err != nil {
			return E("internal")
		}
		if ks.State != "off" {
			return &Err{Code: "kill_switch_active", Extra: map[string]any{"state": ks.State}}
		}
		return nil
	}
	// 1–2. kill switch e configuração
	if e := killed(); e != nil {
		return block(e)
	}
	if !s.Cfg.Enabled {
		return block(errRule("disabled", "send_disabled", nil))
	}
	// 3. validação; da imagem só o sha256, as dimensões e o tamanho chegam à auditoria
	res := ProfileResult{OK: true, Action: r.Kind, Status: "done"}
	text := strings.TrimSpace(r.Text)
	var jpeg []byte
	switch r.Kind {
	case ProfileKindPhoto:
		if len(r.Photo) > 0 && r.PhotoMime != "" {
			if got := sniffImage(r.Photo); got != "" && got != r.PhotoMime {
				return block(imgErr("image_mime_mismatch", map[string]any{"declared": r.PhotoMime, "detected": got}))
			}
		}
		b, info, e := ProcessProfilePhoto(r.Photo, ProfilePhotoMaxBytes)
		if e != nil {
			return block(e)
		}
		jpeg, res.Image = b, &info
		req.Hash, req.Bytes = info.SHA256, int64(info.Bytes)
		req.Preview = fmt.Sprintf("[foto do perfil: %dx%d, %d KB]", info.Width, info.Height, (info.Bytes+1023)/1024)
	case ProfileKindName:
		if !validProfileText(text, MaxProfileNameRunes, false) {
			return block(errRule("invalid_argument", "name", map[string]any{"max_chars": MaxProfileNameRunes}))
		}
		req.Hash, req.Bytes, req.Preview = Hash(text), int64(len(text)), Preview(text)
	case ProfileKindStatus:
		if !validProfileText(text, MaxProfileStatusRunes, true) {
			return block(errRule("invalid_argument", "text", map[string]any{"max_chars": MaxProfileStatusRunes}))
		}
		req.Hash, req.Bytes, req.Preview = Hash(text), int64(len(text)), Preview(text)
	default:
		return ProfileResult{}, E("invalid_argument")
	}
	// 4. limites próprios (não gastam a quota de mensagens)
	quota, e := p.checkLimits(ctx)
	if e != nil {
		return block(e)
	}
	res.Quota = quota
	if r.DryRun {
		res.DryRun, res.Status = true, "would_apply"
		return res, nil
	}
	if own == "" || !p.Client.IsConnected() {
		return block(E("not_connected"))
	}
	if e := killed(); e != nil { // ativado enquanto a imagem era convertida
		return block(e)
	}
	// 5. sem rasto não há alteração: a auditoria também é o contador do limite
	auditID := s.insertAudit(ctx, a, "pending", "", 0)
	if auditID == 0 {
		return ProfileResult{}, E("internal")
	}
	// 6. chamada ao WhatsApp
	cctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	var err error
	switch r.Kind {
	case ProfileKindPhoto:
		res.PictureID, err = p.Client.SetOwnProfilePhoto(cctx, jpeg)
	case ProfileKindName:
		var announced bool
		announced, err = p.Client.SetOwnPushName(cctx, text)
		res.Announced = &announced
	case ProfileKindStatus:
		err = p.Client.SetOwnStatusMessage(cctx, text)
	}
	fctx := context.WithoutCancel(ctx) // o desfecho fica registado mesmo que o cliente desista
	if err != nil {
		f := classifyFailure(err, text)
		f.code = profileErrCode(err)
		s.log().Warn("alteração de perfil falhou", append([]any{"tool", r.Tool, "audit_id", auditID}, f.logAttrs()...)...)
		s.finish(fctx, auditID, 0, "failed", f.auditReason(), nil, start)
		return ProfileResult{}, profileToolErr(f.code)
	}
	s.finish(fctx, auditID, 0, "sent", "", nil, start)
	s.autoGuards(fctx, "")
	res.AuditID = auditID
	res.Quota.HourRemaining--
	res.Quota.DayRemaining--
	return res, nil
}
