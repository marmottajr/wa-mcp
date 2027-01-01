package send

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"wa-mcp/internal/wa"
)

// refused: falha de destinatário tal como o adaptador a devolve.
func refused(jid string) error {
	return &wa.SendError{Reason: wa.ReasonNotOnWhatsApp, Type: "ErrRecipientNotOnWhatsApp",
		Err: fmt.Errorf("recipient is not on WhatsApp: no LID found for %s from server", jid)}
}

func ksState(t *testing.T, e *tenv) string {
	t.Helper()
	st, err := e.ks.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st.State
}

func lastAudit(t *testing.T, db *sql.DB) (outcome, reason string) {
	t.Helper()
	if err := db.QueryRow(`SELECT outcome, COALESCE(block_reason,'') FROM send_audit ORDER BY id DESC LIMIT 1`).Scan(&outcome, &reason); err != nil {
		t.Fatal(err)
	}
	return
}

func TestFailureClassification(t *testing.T) {
	cases := []struct {
		name                 string
		err                  error
		code, reason, typ, e string // e = código devolvido ao chamador
		wa                   int
	}{
		{"fora do WhatsApp", refused("15550001111@s.whatsapp.net"), CodeRecipient, wa.ReasonNotOnWhatsApp, "ErrRecipientNotOnWhatsApp", CodeRecipient, 0},
		{"recusa 4xx", &wa.SendError{Reason: wa.ReasonRefused, Type: "IQError", Code: 406, Err: errors.New("x")}, CodeRecipient, wa.ReasonRefused, "IQError", CodeRecipient, 406},
		{"5xx", &wa.SendError{Type: "ErrServerReturnedError", Code: 500, Err: errors.New("server returned error 500")}, "server_error", "", "ErrServerReturnedError", "internal", 500},
		{"timeout", &wa.SendError{Type: "ErrMessageTimedOut", Err: errors.New("timed out waiting for message send response")}, "timeout", "", "ErrMessageTimedOut", "internal", 0},
		{"sem ligação", errors.New("websocket not connected"), "not_connected", "", "*errors.errorString", "not_connected", 0},
		{"desconhecido é geral", fmt.Errorf("a: %w", errors.New("algo novo")), "server_error", "", "*errors.errorString", "internal", 0},
	}
	for _, c := range cases {
		f := newFailure(c.err)
		if f.Code != c.code || f.Reason != c.reason || f.Type != c.typ || f.WACode != c.wa || f.toolErr().Code != c.e {
			t.Errorf("%s: %+v → %s", c.name, f, f.toolErr().Code)
		}
	}
}

// O incidente: o mesmo destinatário falha várias vezes; os outros continuam a receber.
func TestSingleRecipientFailuresDoNotEngageKillSwitch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	bad := known(1)
	e.fc.failTo = map[string]error{bad: refused(bad)}
	for i := 0; i < 3; i++ {
		_, err := e.svc.Execute(ctx, textReq(bad, fmt.Sprintf("t%d", i), ""))
		if code(err) != CodeRecipient || err.Rule != wa.ReasonNotOnWhatsApp {
			t.Fatalf("falha %d: %+v", i, err)
		}
	}
	// 4.ª: em pausa, sem nova tentativa
	_, err := e.svc.Execute(ctx, textReq(bad, "t4", ""))
	if code(err) != CodeRecipient || err.Rule != "recipient_cooldown" || err.RetryAfter < 1 || err.RetryAfter > 900 {
		t.Fatalf("pausa: %+v", err)
	}
	if auditCount(t, e.db, "failed") != 3 || auditCount(t, e.db, "blocked") != 1 {
		t.Fatal("auditoria")
	}
	if st := ksState(t, e); st != "off" {
		t.Fatalf("kill switch: %s", st)
	}
	if _, err := e.svc.Execute(ctx, textReq(known(2), "olá", "")); err != nil {
		t.Fatalf("outro destinatário: %v", err)
	}
	// passados 15 min volta a tentar; com êxito, a contagem recomeça
	e.advance(recipientCooldown + time.Second)
	e.fc.failTo = nil
	if _, err := e.svc.Execute(ctx, textReq(bad, "t5", "")); err != nil {
		t.Fatalf("depois da pausa: %v", err)
	}
	if len(e.svc.strikes) != 0 {
		t.Fatalf("contagem não reposta: %v", e.svc.strikes)
	}
}

func TestDifferentRecipientsFailingEngageKillSwitch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fc.failTo = map[string]error{}
	for i := 1; i <= 3; i++ {
		e.fc.failTo[known(i)] = refused(known(i))
	}
	for _, i := range []int{1, 1, 2} { // repetir o mesmo não conta duas vezes
		e.svc.Execute(ctx, textReq(known(i), "x", ""))
	}
	if st := ksState(t, e); st != "off" {
		t.Fatalf("2 destinatários: %s", st)
	}
	e.svc.Execute(ctx, textReq(known(3), "x", ""))
	if st, _ := e.ks.Get(ctx); st.State != "read_only" || st.SetBy != "auto:send_failures" {
		t.Fatalf("3 destinatários: %+v", st)
	}
}

func TestSuccessResetsDifferentRecipients(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fc.failTo = map[string]error{}
	for i := 1; i <= 4; i++ {
		e.fc.failTo[known(i)] = refused(known(i))
	}
	for _, i := range []int{1, 2, 5, 3, 4} { // 5 é entregue
		e.svc.Execute(ctx, textReq(known(i), fmt.Sprintf("m%d", i), ""))
	}
	if st := ksState(t, e); st != "off" {
		t.Fatalf("kill switch: %s", st)
	}
}

// Falhas gerais contam mesmo quando são todas para o mesmo destinatário, e as de destinatário não as apagam.
func TestGeneralFailuresStillEngageKillSwitch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	general := errors.New("timed out waiting for message send response")
	e.fc.failTo = map[string]error{known(1): general, known(2): refused(known(2))}
	for _, i := range []int{1, 1, 2} {
		e.svc.Execute(ctx, textReq(known(i), "x", ""))
	}
	if st := ksState(t, e); st != "off" {
		t.Fatalf("2 gerais + 1 de destinatário: %s", st)
	}
	e.svc.Execute(ctx, textReq(known(1), "x", ""))
	if st := ksState(t, e); st != "read_only" {
		t.Fatalf("3 gerais: %s", st)
	}
}

func TestOriginalErrorRecordedWithoutContent(t *testing.T) {
	e := setup(t)
	var buf bytes.Buffer
	e.svc.Log = slog.New(slog.NewJSONHandler(&buf, nil)) // sem o handler que mascara: o valor já tem de vir limpo
	const secret = "texto muito privado"
	const token = "exemplo-falso-aaaaaaaaaaaaaaaaaaaaaaaa"
	to := known(1)
	e.fc.failTo = map[string]error{to: &wa.SendError{Type: "ErrServerReturnedError", Code: 503,
		Err: fmt.Errorf("server returned error 503 for %s: %s https://mmg.whatsapp.net/x?auth=abc %s", to, secret, token)}}
	e.svc.Execute(context.Background(), textReq(to, secret, ""))
	outcome, reason := lastAudit(t, e.db)
	if outcome != "failed" {
		t.Fatal(outcome)
	}
	for where, s := range map[string]string{"auditoria": reason, "log": buf.String()} {
		for _, want := range []string{"server_error", "ErrServerReturnedError", "503", "server returned error", "…0001@s.whatsapp.net"} {
			if !strings.Contains(s, want) {
				t.Errorf("%s sem %q: %s", where, want, s)
			}
		}
		for _, bad := range []string{secret, token, "auth=abc", "mmg.whatsapp.net", strings.TrimSuffix(to, "@s.whatsapp.net")} {
			if strings.Contains(s, bad) {
				t.Errorf("%s revela %q: %s", where, bad, s)
			}
		}
	}
	var obCode string
	e.db.QueryRow(`SELECT error_code FROM outbox ORDER BY id DESC LIMIT 1`).Scan(&obCode)
	if obCode != "server_error" {
		t.Fatalf("outbox: %q", obCode)
	}
}

// Se o cliente desiste a meio, a falha fica registada na mesma.
func TestFailureRecordedAfterClientCancel(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	r := textReq(known(1), "x", "")
	r.Build = func(chat, id string) (wa.OutMessage, error) { cancel(); return wa.OutMessage{}, ctx.Err() }
	e.svc.Execute(ctx, r)
	if outcome, reason := lastAudit(t, e.db); outcome != "failed" || !strings.Contains(reason, "context canceled") {
		t.Fatalf("%s %s", outcome, reason)
	}
}

func TestRecipientFailureIsIdempotent(t *testing.T) {
	e := setup(t)
	e.fc.failTo = map[string]error{known(1): refused(known(1))}
	for i := 0; i < 2; i++ {
		if _, err := e.svc.Execute(context.Background(), textReq(known(1), "x", "req-1")); code(err) != CodeRecipient {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if auditCount(t, e.db, "failed") != 1 {
		t.Fatal("repetir o mesmo client_request_id não pode tentar outra vez")
	}
}

func TestUnknownNumberCheckedBeforeSending(t *testing.T) {
	for _, to := range []string{"+15550001111", "15550001111@s.whatsapp.net"} {
		e := setup(t)
		ctx := context.Background()
		e.fc.notOnWA = map[string]bool{"+15550001111": true}
		_, err := e.svc.Execute(ctx, textReq(to, "x", ""))
		if code(err) != CodeRecipient || err.Rule != wa.ReasonNotOnWhatsApp || e.fc.count() != 0 {
			t.Fatalf("%s: %+v enviadas=%d", to, err, e.fc.count())
		}
		if len(e.fc.lookups) != 1 || e.fc.lookups[0] != "+15550001111" {
			t.Fatalf("%s: consultas %v", to, e.fc.lookups)
		}
		for i := 0; i < 4; i++ { // insistir: nem kill switch, nem consultas sem fim
			e.svc.Execute(ctx, textReq(to, "x", ""))
		}
		if st := ksState(t, e); st != "off" || len(e.fc.lookups) != 3 {
			t.Fatalf("%s: kill switch %s, %d consultas", to, st, len(e.fc.lookups))
		}
		e.fc.notOnWA = nil
		e.advance(recipientCooldown + time.Second)
		if r, err := e.svc.Execute(ctx, textReq(to, "x", "")); err != nil || r.ChatJID != "15550001111@s.whatsapp.net" || r.RecipientKind != "new" {
			t.Fatalf("%s no WhatsApp: %+v %v", to, r, err)
		}
	}
}

func TestNoLookupForKnownGroupSelfAndLID(t *testing.T) {
	e := setup(t)
	for _, to := range []string{known(0), "+" + strings.TrimSuffix(known(1), "@s.whatsapp.net"), group, ownPN, ownLID, "88800000000001@lid"} {
		if _, err := e.svc.Execute(context.Background(), textReq(to, "para "+to, "")); err != nil {
			t.Fatalf("%s: %v", to, err)
		}
	}
	if len(e.fc.lookups) != 0 {
		t.Fatalf("consultas indevidas: %v", e.fc.lookups)
	}
}

// O servidor pode responder com outro JID para o mesmo número: as guardas valem para esse.
func TestGuardsApplyToResolvedJID(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fc.resolveTo = map[string]string{"+15550001111": "1555922222222@s.whatsapp.net", "+15550002222": known(3)}
	if _, err := e.svc.Execute(ctx, textReq("15550001111@s.whatsapp.net", "x", "")); code(err) != "recipient_not_allowed" || e.fc.count() != 0 {
		t.Fatalf("send_blocked contornado: %v", err)
	}
	if r, err := e.svc.Execute(ctx, textReq("15550002222@s.whatsapp.net", "x", "")); err != nil || r.ChatJID != known(3) || r.RecipientKind != "known" {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestLookupFailureIsGeneralAndRecorded(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fc.lookupErr = &wa.SendError{Type: "IQError", Code: 429, Err: errors.New("failed to send usync query: info query returned status 429: rate-overlimit")}
	for i := 0; i < 3; i++ {
		if _, err := e.svc.Execute(ctx, textReq("15550001111@s.whatsapp.net", "x", "")); code(err) != "internal" {
			t.Fatalf("%d: %v", i, err)
		}
	}
	if _, reason := lastAudit(t, e.db); !strings.Contains(reason, "wa_code=429") || !strings.Contains(reason, "rate-overlimit") {
		t.Fatalf("auditoria: %s", reason)
	}
	if st := ksState(t, e); st != "read_only" {
		t.Fatalf("kill switch: %s", st)
	}
}
