package mcpserver

import (
	"context"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/send"
	"wa-mcp/internal/tts"
	"wa-mcp/internal/wa"
)

type VoiceTTSIn struct {
	To string `json:"to" jsonschema:"JID ou E.164"`
	SendCommon
	Texto  string        `json:"texto" jsonschema:"o que será falado, 1–4096 caracteres"`
	Quoted *MessageRefIn `json:"quoted,omitempty"`
}

type VoiceTTSOut struct {
	SendOut
	TTSGenerationS *float64 `json:"tts_generation_s,omitempty" jsonschema:"tempo que o serviço TTS levou (fila, carga e geração)"`
	TTSCold        *bool    `json:"tts_cold,omitempty" jsonschema:"true = o modelo estava descarregado e foi carregado para este pedido"`
}

func registerSendTTS(s *mcp.Server, d *Deps) {
	sd := d.Send
	const name = "send_voice_note_tts"
	addTool(s, d, name,
		"Gera fala a partir de um texto (TTS local, voz sintética) e envia-a como NOTA DE VOZ para UM destinatário. Mesmas guardas e mesmo limite por hora de send_voice_note_audio. "+
			"Pode demorar minutos com textos longos: use client_request_id e, se a chamada expirar, repita com o mesmo. dry_run valida as guardas sem gerar áudio.",
		"send", func(ctx context.Context, in VoiceTTSIn) (VoiceTTSOut, string) {
			var out VoiceTTSOut
			if !validText(in.Texto, tts.MaxChars) || len(in.ClientRequestID) > 64 {
				return out, "invalid_argument"
			}
			if !sd.TTS.Configured() {
				return out, tts.CodeNotConfigured
			}
			var q *wa.OutQuote
			if in.Quoted != nil {
				t, code := loadTarget(ctx, d.DB, *in.Quoted)
				if code != "" {
					return out, code
				}
				q = sd.quote(t)
			}
			r := baseReq(ctx, name, in.SendCommon)
			r.To, r.Kind, r.AllowNew, r.Preview = in.To, "ptt", true, "[nota de voz]"
			r.ReqHash = send.Hash(name, in.To, in.Texto) // o áudio varia entre gerações: não entra
			// guardas antes de ocupar a GPU; o envio volta a passar por todas
			res, done, e := sd.Svc.Preflight(ctx, r)
			if done || e != nil {
				out.Result = res
				return out, errOut(ctx, e)
			}
			a, te := sd.TTS.Synthesize(ctx, in.Texto)
			if te != nil {
				return out, d.ttsErr(ctx, te)
			}
			p, e := sd.Conv.Prepare(ctx, "ptt", a.Data, a.MIME, "", true)
			if e != nil {
				if e.Code == "invalid_argument" { // o áudio é do serviço, não do chamador
					return out, d.ttsErr(ctx, &tts.Error{Code: tts.CodeError, Rule: "invalid_audio"})
				}
				return out, e.Code
			}
			res, e = sd.Svc.Execute(ctx, voiceReq(r, p, q))
			out.SendOut = voiceOut(res, p)
			out.TTSGenerationS, out.TTSCold = a.GenerationS, a.Cold
			return out, errOut(ctx, e)
		})
}

// ttsErr regista a falha (só metadados) e devolve o código para o chamador.
func (d *Deps) ttsErr(ctx context.Context, e *tts.Error) string {
	det := map[string]any{}
	if e.Rule != "" {
		det["rule"] = e.Rule
	}
	if e.Status != 0 {
		det["http_status"] = e.Status
	}
	if len(det) > 0 {
		setErr(ctx, e.RetryAfter, det)
	}
	if d.Log != nil {
		d.Log.Warn("tts falhou; nada foi enviado", "code", e.Code, "rule", e.Rule, "http_status", e.Status)
	}
	return e.Code
}
