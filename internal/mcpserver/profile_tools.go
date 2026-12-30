package mcpserver

import (
	"context"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/send"
)

// Perfil da própria conta (escopo `profile`, docs/DECISIONS.md n.º 88). Nenhuma ferramenta aceita um alvo.
// Guardas, limites e auditoria em send.ProfileService.

type ProfileDryRun struct {
	DryRun bool `json:"dry_run,omitempty" jsonschema:"valida tudo e aplica as guardas sem alterar o perfil nem gastar o upload"`
}

type ProfilePhotoSourceIn struct {
	UploadID string `json:"upload_id,omitempty" jsonschema:"devolvido por create_upload (depois do PUT/POST); só da mesma chave"`
	URL      string `json:"url,omitempty" jsonschema:"https público; endereços privados são recusados"`
	Base64   string `json:"base64,omitempty" jsonschema:"conteúdo inline (≤ 2 MiB)"`
	Mime     string `json:"mime,omitempty" jsonschema:"obrigatório com base64: image/jpeg ou image/png; tem de coincidir com o conteúdo"`
}

type SetProfilePhotoIn struct {
	Source ProfilePhotoSourceIn `json:"source" jsonschema:"exatamente um de upload_id, url, base64(+mime). JPEG ou PNG não animado, ≤ 20 MiB (base64 ≤ 2 MiB), 64–8000 px por lado, ≤ 40 MP"`
	ProfileDryRun
}

type SetProfileNameIn struct {
	Name string `json:"name" jsonschema:"novo nome, 1–25 caracteres, sem quebras de linha"`
	ProfileDryRun
}

type SetProfileStatusIn struct {
	Text string `json:"text" jsonschema:"novo recado, 1–139 caracteres"`
	ProfileDryRun
}

func registerProfile(s *mcp.Server, d *Deps) {
	const guards = " Só quando o dono pediu. Altera SÓ a própria conta ligada (não há parâmetro de destino). " +
		"Sujeito ao kill switch, a auditoria e a um limite comum às alterações de perfil (5/hora, 10/dia)."
	exec := func(ctx context.Context, tool, kind string, dry ProfileDryRun, fill func(*send.ProfileRequest)) (send.ProfileResult, string) {
		r := send.ProfileRequest{Tool: tool, KeyID: keyIDFrom(ctx), IP: ipFrom(ctx), DryRun: dry.DryRun, Kind: kind}
		fill(&r)
		res, e := d.Send.Profile.Execute(ctx, r)
		return res, errOut(ctx, e)
	}

	addTool(s, d, "set_profile_photo",
		"Troca a FOTO DE PERFIL da própria conta de WhatsApp. O servidor recorta ao centro, reduz para ≤ 640×640 e envia um JPEG sem metadados."+guards,
		"profile", func(ctx context.Context, in SetProfilePhotoIn) (send.ProfileResult, string) {
			src := SourceIn{UploadID: in.Source.UploadID, URL: in.Source.URL, Base64: in.Source.Base64, Mime: strings.ToLower(strings.TrimSpace(in.Source.Mime))}
			data, mt, _, uploadID, code := d.loadSource(ctx, src)
			if code != "" {
				return send.ProfileResult{}, code
			}
			if src.Base64 == "" {
				mt = "" // o mime do upload ou do servidor remoto não é de confiança: conta o conteúdo real
			}
			res, code := exec(ctx, "set_profile_photo", send.ProfileKindPhoto, in.ProfileDryRun, func(r *send.ProfileRequest) { r.Photo, r.PhotoMime = data, mt })
			if code == "" && !res.DryRun && uploadID != "" {
				_, _ = d.DB.ExecContext(context.WithoutCancel(ctx), `UPDATE uploads SET state='used' WHERE upload_id=?`, uploadID)
			}
			return res, code
		})

	addTool(s, d, "set_profile_name",
		"Muda o NOME (push name) da própria conta de WhatsApp, o que os outros veem quando não têm o número na agenda."+guards,
		"profile", func(ctx context.Context, in SetProfileNameIn) (send.ProfileResult, string) {
			return exec(ctx, "set_profile_name", send.ProfileKindName, in.ProfileDryRun, func(r *send.ProfileRequest) { r.Text = in.Name })
		})

	addTool(s, d, "set_profile_status",
		"Muda o RECADO (about) do perfil da própria conta de WhatsApp. Não publica status/stories."+guards,
		"profile", func(ctx context.Context, in SetProfileStatusIn) (send.ProfileResult, string) {
			return exec(ctx, "set_profile_status", send.ProfileKindStatus, in.ProfileDryRun, func(r *send.ProfileRequest) { r.Text = in.Text })
		})
}
