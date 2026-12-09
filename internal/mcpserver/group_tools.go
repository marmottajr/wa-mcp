package mcpserver

import (
	"context"
	"database/sql"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/contract"
	"wa-mcp/internal/send"
)

// Gestão de grupos (escopo `groups`, ver docs/DECISIONS.md). Todas as operações passam por
// send.GroupService.Execute: kill switch, lista de exclusão, validação, idempotência, limites próprios,
// auditoria (send_audit, content_kind group_*) e fila serializada partilhada com os envios.
// Nomes e descrições (do grupo e dos participantes) voltam SEMPRE em untrusted_content.

type GroupCommon struct {
	ClientRequestID string `json:"client_request_id,omitempty" jsonschema:"idempotência (≤ 64): gere um UUID por intenção; repetir devolve o resultado anterior (duplicate:true); o mesmo id com parâmetros diferentes → duplicate_request"`
	DryRun          bool   `json:"dry_run,omitempty" jsonschema:"valida e aplica as guardas sem chamar o WhatsApp (o papel de admin é verificado só pelo arquivo)"`
}

type GroupParticipantsIn struct {
	GroupJID     string   `json:"group_jid" jsonschema:"JID do grupo (…@g.us), obtido em list_groups; nunca um nome"`
	Participants []string `json:"participants" jsonschema:"1 a max_participants_per_call (padrão 20): JIDs @s.whatsapp.net ou @lid, ou telefones E.164 (+<cc><número>); nunca nomes; duplicados são ignorados; o próprio número é recusado"`
	GroupCommon
}

type GroupInviteGetIn struct {
	GroupJID string `json:"group_jid" jsonschema:"JID do grupo (…@g.us)"`
	DryRun   bool   `json:"dry_run,omitempty" jsonschema:"valida e aplica as guardas sem pedir o link ao WhatsApp"`
}

type GroupInviteResetIn struct {
	GroupJID string `json:"group_jid" jsonschema:"JID do grupo (…@g.us)"`
	GroupCommon
}

type GroupCreateIn struct {
	Name         string   `json:"name" jsonschema:"nome do grupo (1–100 caracteres, sem quebras de linha)"`
	Participants []string `json:"participants,omitempty" jsonschema:"0 a max_participants_per_call: JIDs @s.whatsapp.net/@lid ou E.164; o dono entra sozinho (não o inclua)"`
	GroupCommon
}

type GroupSetNameIn struct {
	GroupJID string `json:"group_jid" jsonschema:"JID do grupo (…@g.us)"`
	Name     string `json:"name" jsonschema:"novo nome (1–100 caracteres, sem quebras de linha)"`
	GroupCommon
}

type GroupSetDescriptionIn struct {
	GroupJID    string `json:"group_jid" jsonschema:"JID do grupo (…@g.us)"`
	Description string `json:"description" jsonschema:"nova descrição (≤ 2048 caracteres); vazio APAGA a descrição"`
	GroupCommon
}

type GroupOut struct {
	Notice string `json:"notice"`
	send.GroupResult
	Untrusted struct {
		GroupName string `json:"group_name,omitempty"`
	} `json:"untrusted_content"`
}

func groupReq(ctx context.Context, tool, kind string, c GroupCommon) send.GroupRequest {
	return send.GroupRequest{Tool: tool, KeyID: keyIDFrom(ctx), IP: ipFrom(ctx), ClientRequestID: c.ClientRequestID, DryRun: c.DryRun, Kind: kind}
}

// groupExec executa e acrescenta os nomes (não confiáveis) do arquivo em untrusted_content.
func (d *Deps) groupExec(ctx context.Context, r send.GroupRequest) (GroupOut, string) {
	out := GroupOut{Notice: contract.UntrustedNotice}
	if len(r.ClientRequestID) > 64 || len(r.Participants) > 200 {
		return out, "invalid_argument"
	}
	res, e := d.Send.Groups.Execute(ctx, r)
	if e != nil {
		return out, errOut(ctx, e)
	}
	out.GroupResult = res
	for i := range out.Participants {
		var n sql.NullString
		_ = d.DB.QueryRowContext(ctx, `SELECT `+nameOf("x.j")+` FROM (SELECT ? AS j) x`, out.Participants[i].JID).Scan(&n)
		out.Participants[i].Untrusted.Name = n.String
	}
	name := res.GroupName
	if name == "" && res.GroupJID != "" {
		var n sql.NullString
		_ = d.DB.QueryRowContext(ctx, `SELECT name FROM chats WHERE jid=? AND mcp_denied=0`, res.GroupJID).Scan(&n)
		name = n.String
	}
	out.Untrusted.GroupName = name
	return out, ""
}

func registerGroupAdmin(s *mcp.Server, d *Deps) {
	partTool := func(name, kind, desc string) {
		addTool(s, d, name, desc, "groups", func(ctx context.Context, in GroupParticipantsIn) (GroupOut, string) {
			r := groupReq(ctx, name, kind, in.GroupCommon)
			r.GroupJID, r.Participants = in.GroupJID, in.Participants
			return d.groupExec(ctx, r)
		})
	}

	partTool("group_add_participants", send.GroupKindAdd,
		"Adiciona pessoas a um grupo onde o dono é ADMIN. Só quando o dono pediu. Resultado por participante (ok/error/skipped, code, wa_code): "+
			"privacy_restricted (403) = a privacidade da pessoa não deixa adicionar; se invite_possible=true o WhatsApp permite convidá-la, mas o servidor NUNCA envia o convite sozinho. "+
			"Sujeito a kill switch, lista de exclusão, limites de grupos (inclui quota de participantes desconhecidos do arquivo) e auditoria.")
	partTool("group_remove_participants", send.GroupKindRemove,
		"Remove pessoas de um grupo onde o dono é ADMIN. Só quando o dono pediu. Quem já não está no grupo vem como skipped/not_participant. Mesmas guardas.")
	partTool("group_promote_admins", send.GroupKindPromote,
		"Promove participantes a ADMIN de um grupo onde o dono é admin. Quem já é admin vem como skipped/already_admin. Mesmas guardas.")
	partTool("group_demote_admins", send.GroupKindDemote,
		"Retira o papel de admin a participantes de um grupo onde o dono é admin (continuam no grupo). Quem não é admin vem como skipped/not_admin. Mesmas guardas.")

	addTool(s, d, "group_get_invite_link",
		"Consulta o link de convite ATUAL de um grupo onde o dono é admin. O link é um SEGREDO (quem o tiver entra no grupo): não o partilhe sem o dono pedir. "+
			"Escopo groups, auditado (só o hash do link), sujeito ao kill switch e a um limite por hora.",
		"groups", func(ctx context.Context, in GroupInviteGetIn) (GroupOut, string) {
			r := groupReq(ctx, "group_get_invite_link", send.GroupKindInviteGet, GroupCommon{DryRun: in.DryRun})
			r.GroupJID = in.GroupJID
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_reset_invite_link",
		"REVOGA o link de convite atual de um grupo onde o dono é admin e gera um novo (no WhatsApp revogar = gerar outro: não há link \"desligado\"). "+
			"O link antigo deixa de funcionar imediatamente. Devolve o novo link (segredo). Numa repetição idempotente o link não é devolvido: use group_get_invite_link.",
		"groups", func(ctx context.Context, in GroupInviteResetIn) (GroupOut, string) {
			r := groupReq(ctx, "group_reset_invite_link", send.GroupKindInviteReset, in.GroupCommon)
			r.GroupJID = in.GroupJID
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_create",
		"Cria um grupo novo (o dono fica criador/admin) com participantes iniciais opcionais. Só quando o dono pediu. Resultado por participante como em group_add_participants. "+
			"Limite próprio de criações por dia.",
		"groups", func(ctx context.Context, in GroupCreateIn) (GroupOut, string) {
			r := groupReq(ctx, "group_create", send.GroupKindCreate, in.GroupCommon)
			r.Name, r.Participants = in.Name, in.Participants
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_set_name",
		"Muda o nome de um grupo (exige admin se o grupo só deixar admins editar). Só quando o dono pediu. Mesmas guardas.",
		"groups", func(ctx context.Context, in GroupSetNameIn) (GroupOut, string) {
			r := groupReq(ctx, "group_set_name", send.GroupKindSetName, in.GroupCommon)
			r.GroupJID, r.Name = in.GroupJID, in.Name
			return d.groupExec(ctx, r)
		})

	addTool(s, d, "group_set_description",
		"Muda (ou apaga, se vazia) a descrição de um grupo (exige admin se o grupo só deixar admins editar). Só quando o dono pediu. Mesmas guardas.",
		"groups", func(ctx context.Context, in GroupSetDescriptionIn) (GroupOut, string) {
			r := groupReq(ctx, "group_set_description", send.GroupKindSetTopic, in.GroupCommon)
			r.GroupJID, r.Topic = in.GroupJID, in.Description
			return d.groupExec(ctx, r)
		})
}
