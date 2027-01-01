package send

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"wa-mcp/internal/wa"
)

func refused(code int) error {
	return &wa.SendError{Type: "message_refused", Code: code, Reason: wa.ReasonRefused, Err: fmt.Errorf("server returned error %d", code)}
}

func ksState(t *testing.T, e *tenv) string {
	t.Helper()
	st, err := e.ks.Get(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st.State + "|" + st.SetBy
}

func lastReason(t *testing.T, e *tenv) string {
	t.Helper()
	var r string
	if err := e.db.QueryRow(`SELECT outcome||'|'||COALESCE(block_reason,'') FROM send_audit ORDER BY id DESC LIMIT 1`).Scan(&r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestClassifyFailure(t *testing.T) {
	general := &wa.SendError{Type: "message_refused", Code: 463, Err: errors.New("server returned error 463")}
	for _, c := range []struct {
		err             error
		code, tool, typ string
	}{
		{refused(403), CodeRecipientUnavailable, CodeRecipientUnavailable, "message_refused"},
		{fmt.Errorf("contexto: %w", refused(404)), CodeRecipientUnavailable, CodeRecipientUnavailable, "message_refused"},
		{general, "server_error", "internal", "message_refused"},
		{&wa.SendError{Type: "disconnected", Err: errors.New("websocket not connected")}, "not_connected", "not_connected", "disconnected"},
		{context.DeadlineExceeded, "timeout", "internal", "context.deadlineExceededError"},
		{errors.New("server returned error 500"), "server_error", "internal", "*errors.errorString"},
	} {
		f := classifyFailure(c.err)
		if f.code != c.code || f.toolErr().Code != c.tool || f.typ != c.typ {
			t.Errorf("%v: %+v → %s", c.err, f, f.toolErr().Code)
		}
	}
}

// O incidente: um só destinatário falha sempre. Os outros continuam a receber.
func TestOneRecipientNeverTripsKillSwitch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fc.failTo = map[string]error{known(0): refused(404)}
	for i := 0; i < 3; i++ {
		_, err := e.svc.Execute(ctx, textReq(known(0), fmt.Sprintf("r%d", i), ""))
		if code(err) != CodeRecipientUnavailable || err.Rule != "" || err.Extra["reason"] != wa.ReasonRefused || err.Extra["wa_code"] != 404 {
			t.Fatalf("falha %d: %+v", i, err)
		}
	}
	// pausa: recusado sem chegar ao WhatsApp, mesmo que já pudesse receber
	e.fc.failTo = nil
	_, err := e.svc.Execute(ctx, textReq(known(0), "r4", ""))
	if code(err) != CodeRecipientUnavailable || err.Rule != "recipient_cooldown" || err.RetryAfter < 1 || err.RetryAfter > 900 || !err.Unsent {
		t.Fatalf("pausa: %+v", err)
	}
	if got := ksState(t, e); got != "off|" {
		t.Fatalf("kill switch: %s", got)
	}
	if _, err := e.svc.Execute(ctx, textReq(known(1), "outro", "")); err != nil {
		t.Fatalf("outro destinatário: %v", err)
	}
	if _, err := e.svc.Execute(ctx, textReq(known(0), "ainda", "")); code(err) != CodeRecipientUnavailable {
		t.Fatalf("o sucesso de outro não levanta a pausa: %v", err)
	}
	e.advance(recipientCooldown)
	if _, err := e.svc.Execute(ctx, textReq(known(0), "r5", "")); err != nil {
		t.Fatalf("depois da pausa: %v", err)
	}
}

func TestDifferentRecipientsTripKillSwitch(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fc.fail = refused(403)
	for i, to := range []string{known(0), known(0), known(1)} {
		e.svc.Execute(ctx, textReq(to, fmt.Sprintf("d%d", i), ""))
	}
	if got := ksState(t, e); got != "off|" {
		t.Fatalf("2 destinatários: %s", got)
	}
	e.svc.Execute(ctx, textReq(known(2), "d3", ""))
	if got := ksState(t, e); got != "read_only|auto:send_failures" {
		t.Fatalf("3 destinatários: %s", got)
	}
}

func TestGeneralFailuresStillTripKillSwitch(t *testing.T) {
	ctx := context.Background()
	for _, general := range []error{errors.New("server returned error 500"), context.DeadlineExceeded, errors.New("websocket not connected"),
		&wa.SendError{Type: "message_refused", Code: 463, Err: errors.New("server returned error 463")}} {
		e := setup(t)
		e.fc.fail = general
		for i := 0; i < 3; i++ { // mesmo destinatário: uma falha geral conta sempre
			if got := ksState(t, e); got != "off|" {
				t.Fatalf("%v: cedo demais: %s", general, got)
			}
			e.svc.Execute(ctx, textReq(known(0), fmt.Sprintf("g%d", i), ""))
		}
		if got := ksState(t, e); got != "read_only|auto:send_failures" {
			t.Fatalf("%v: %s", general, got)
		}
		// desligado pelo dono: uma falha de destinatário não o volta a ligar
		_ = e.ks.Off(ctx)
		e.fc.fail = refused(404)
		e.svc.Execute(ctx, textReq(known(1), "x", ""))
		if got := ksState(t, e); !strings.HasPrefix(got, "off|") {
			t.Fatalf("%v: religado: %s", general, got)
		}
	}
}

// Todos os tipos de envio passam pela mesma contagem.
func TestRecipientFailureEveryKind(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"text", "image", "ptt", "reaction", "edit", "read"} {
		e := setup(t)
		e.fc.fail = refused(404)
		for i := 0; i < 4; i++ {
			r := textReq(known(0), fmt.Sprintf("k%d", i), "")
			r.Kind = kind
			if kind == "read" {
				r.Build, r.Read = nil, []ReadBatch{{SenderJID: known(0), IDs: []string{"X"}}}
			}
			if _, err := e.svc.Execute(ctx, r); code(err) != CodeRecipientUnavailable {
				t.Fatalf("%s %d: %v", kind, i, err)
			}
		}
		if got := ksState(t, e); got != "off|" {
			t.Fatalf("%s: %s", kind, got)
		}
	}
}

func TestOriginalErrorRecordedWithoutContent(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var logs bytes.Buffer
	e.svc.Log = slog.New(slog.NewJSONHandler(&logs, nil))
	const secret = "encontro marcado amanhã"
	e.fc.fail = &wa.SendError{Type: "iq_error", Code: 404, Reason: wa.ReasonLookupFailed,
		Err: errors.New(`failed to get user info for 15559110000@s.whatsapp.net to fill LID cache: info query returned status 404: item-not-found ` +
			secret + ` https://media.example/x?auth=abc123 token=zzz999 "citado"`)}
	_, err := e.svc.Execute(ctx, textReq(known(0), secret, "req-f"))
	if code(err) != CodeRecipientUnavailable {
		t.Fatal(err)
	}
	reason := lastReason(t, e)
	for name, out := range map[string]string{"auditoria": reason, "log": logs.String()} {
		for _, want := range []string{"iq_error", "404", "item-not-found", "fill LID cache", CodeRecipientUnavailable} {
			if !strings.Contains(out, want) {
				t.Errorf("%s sem %q: %s", name, want, out)
			}
		}
		for _, leak := range []string{secret, "15559110000", "1555911", "abc123", "zzz999", "media.example", "citado"} {
			if strings.Contains(out, leak) {
				t.Errorf("%s com %q: %s", name, leak, out)
			}
		}
	}
	// o chamador não recebe o texto do erro; o outbox fica só com o código e a repetição devolve-o
	if s := fmt.Sprint(err.Extra); strings.Contains(s, "item-not-found") {
		t.Errorf("detalhes: %s", s)
	}
	var ob string
	e.db.QueryRow(`SELECT error_code FROM outbox WHERE client_request_id='req-f'`).Scan(&ob)
	if ob != CodeRecipientUnavailable {
		t.Errorf("outbox: %q", ob)
	}
	if _, err := e.svc.Execute(ctx, textReq(known(0), secret, "req-f")); code(err) != CodeRecipientUnavailable {
		t.Errorf("repetição: %v", err)
	}
}

// Um cliente que desiste não pode deixar a falha por registar.
func TestFailureRecordedAfterCallerGivesUp(t *testing.T) {
	e := setup(t)
	ctx, cancel := context.WithCancel(context.Background())
	r := textReq(known(0), "x", "")
	r.Build = func(string, string) (wa.OutMessage, error) { cancel(); return wa.OutMessage{}, ctx.Err() }
	e.svc.Execute(ctx, r)
	if got := lastReason(t, e); !strings.HasPrefix(got, "failed|server_error: tipo=") || !strings.Contains(got, "context canceled") {
		t.Fatal(got)
	}
}

func TestNumberLookup(t *testing.T) {
	ctx := context.Background()
	for _, to := range []string{"+15550001111", "15550001111@s.whatsapp.net"} {
		e := setup(t)
		if r, err := e.svc.Execute(ctx, textReq(to, "olá", "")); err != nil || r.ChatJID != "15550001111@s.whatsapp.net" || r.RecipientKind != "new" {
			t.Fatalf("%s: %+v %v", to, r, err)
		}
		if len(e.fc.lookups) != 1 || e.fc.lookups[0] != "+15550001111" {
			t.Fatalf("%s: consultas %v", to, e.fc.lookups)
		}
		if _, err := e.svc.Execute(ctx, textReq(to, "de novo", "")); err != nil || len(e.fc.lookups) != 1 {
			t.Fatalf("%s: já conhecido não se consulta: %v %v", to, err, e.fc.lookups)
		}

		e = setup(t)
		e.fc.absent = map[string]bool{"+15550001111": true}
		for i := 0; i < 5; i++ {
			_, err := e.svc.Execute(ctx, textReq(to, fmt.Sprintf("n%d", i), ""))
			if code(err) != CodeRecipientUnavailable || !err.Unsent {
				t.Fatalf("%s %d: %+v", to, i, err)
			}
			if i < 3 && err.Extra["reason"] != wa.ReasonNotOnWhatsApp {
				t.Fatalf("%s %d: %+v", to, i, err)
			}
		}
		if e.fc.count() != 0 || len(e.fc.lookups) != 3 || ksState(t, e) != "off|" {
			t.Fatalf("%s: enviadas=%d consultas=%d ks=%s", to, e.fc.count(), len(e.fc.lookups), ksState(t, e))
		}
	}
	// grupo, LID, self-chat e contactos com histórico seguem sem consulta
	e := setup(t)
	e.fc.lookupErr = errors.New("não devia consultar")
	for _, to := range []string{group, "99900000077@lid", ownPN, ownLID, known(0)} {
		if _, err := e.svc.Execute(ctx, textReq(to, "para "+to, "")); err != nil {
			t.Fatalf("%s: %v", to, err)
		}
	}
	if len(e.fc.lookups) != 0 {
		t.Fatal(e.fc.lookups)
	}
}

// A consulta que falha por um problema geral conta como um envio falhado.
func TestLookupFailure(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fc.lookupErr = errors.New("info query returned status 503: service-unavailable")
	for i := 0; i < 3; i++ {
		_, err := e.svc.Execute(ctx, textReq("15550001111@s.whatsapp.net", fmt.Sprintf("l%d", i), ""))
		if code(err) != "internal" {
			t.Fatal(err)
		}
		if got := lastReason(t, e); !strings.HasPrefix(got, "blocked|internal: tipo=") || !strings.Contains(got, "503") {
			t.Fatal(got)
		}
	}
	if got := ksState(t, e); got != "read_only|auto:send_failures" || e.fc.count() != 0 {
		t.Fatal(got)
	}
}

// O WhatsApp pode responder com outra forma do número: valem os bloqueios do chat que vai ser usado.
func TestLookupAnswersWithBlockedChat(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.svc.Client = phoneClient{e.fc, "1555922222222@s.whatsapp.net"} // send_blocked
	if _, err := e.svc.Execute(ctx, textReq("15550001111@s.whatsapp.net", "x", "")); code(err) != "recipient_not_allowed" {
		t.Fatal(err)
	}
	e.db.Exec(`UPDATE chats SET mcp_denied=1 WHERE jid=?`, known(3))
	e.svc.Client = phoneClient{e.fc, known(3)}
	if _, err := e.svc.Execute(ctx, textReq("15550001112@s.whatsapp.net", "x", "")); code(err) != "chat_denied" || e.fc.count() != 0 {
		t.Fatal(err)
	}
}

func TestRecipientFailuresExpire(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.fc.fail = refused(404)
	for i := 0; i < 6; i++ { // espaçadas: nunca há 3 na janela
		if _, err := e.svc.Execute(ctx, textReq(known(0), fmt.Sprintf("s%d", i), "")); code(err) != CodeRecipientUnavailable || err.Rule != "" {
			t.Fatalf("%d: %+v", i, err)
		}
		e.advance(recipientCooldown + time.Second)
	}
	if got := ksState(t, e); got != "off|" {
		t.Fatal(got)
	}
}
