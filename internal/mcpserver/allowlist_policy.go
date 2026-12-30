package mcpserver

import (
	"context"
	"maps"

	"github.com/google/jsonschema-go/jsonschema"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"wa-mcp/internal/contract"
)

// Tool classification for the chat allowlist (docs/ALLOWLIST.md).
//
// The level itself is enforced in internal/send (Service.Execute and GroupService.Execute), the only path to WhatsApp
// for anything third parties can see. This map makes sure no tool is forgotten: with the allowlist enabled an
// unclassified tool always refuses, and TestAllowlistGuard* fails for any tool that is missing here, is classified too
// leniently, or reaches WhatsApp without authorization.

type toolClass int

const (
	classUnknown   toolClass = iota
	classRead                // reads the archive or WhatsApp; nothing visible to third parties. Never filtered.
	classLocal               // changes only this server or the owner's own phone; nothing visible to third parties
	classWrite               // visible to third parties; level read → two-step approval
	classEphemeral           // visible to third parties but pointless later; level read → refused
)

var toolClasses = map[string]toolClass{
	"get_connection_status":  classRead,
	"get_archive_stats":      classRead,
	"list_chats":             classRead,
	"get_chat":               classRead,
	"list_groups":            classRead,
	"get_group_info":         classRead,
	"search_contacts":        classRead,
	"get_contact":            classRead,
	"list_messages":          classRead,
	"get_message":            classRead,
	"get_message_context":    classRead,
	"search_messages":        classRead,
	"get_updates":            classRead,
	"get_media":              classRead,
	"get_transcription":      classRead,
	"get_profile_picture":    classRead,
	"get_send_quota":         classRead,
	"get_audit_log":          classRead,
	"get_chat_authorization": classRead,
	"list_pending_actions":   classRead,

	"request_history_backfill": classLocal, // asks the owner's phone
	"redownload_media":         classLocal, // asks the owner's phone
	"create_upload":            classLocal,
	"engage_kill_switch":       classLocal, // only ever blocks; must work for any chat
	"cancel_pending_action":    classLocal,
	"confirm_pending_action":   classLocal, // has no target of its own: runs a stored classWrite action through the same check

	"send_text":                 classWrite,
	"reply_to_message":          classWrite,
	"react_to_message":          classWrite,
	"edit_message":              classWrite,
	"send_media":                classWrite,
	"send_voice_note_audio":     classWrite,
	"send_voice_note_tts":       classWrite,
	"group_add_participants":    classWrite,
	"group_remove_participants": classWrite,
	"group_promote_admins":      classWrite,
	"group_demote_admins":       classWrite,
	"group_get_invite_link":     classWrite, // not visible by itself, but hands out a secret that lets anyone in
	"group_reset_invite_link":   classWrite,
	"group_create":              classWrite,
	"group_set_name":            classWrite,
	"group_set_description":     classWrite,
	"group_set_photo":           classWrite,
	"group_remove_photo":        classWrite,
	"set_profile_photo":         classWrite, // own account: see ownAccountTools
	"set_profile_name":          classWrite,
	"set_profile_status":        classWrite,

	"mark_as_read": classEphemeral,
}

// ownAccountTools: writes with no target chat. They change only the connected account, so there is no level to check and
// no approval to wait for: they work with an empty allowlist and keep their own output schema.
var ownAccountTools = map[string]bool{
	"set_profile_photo":  true,
	"set_profile_name":   true,
	"set_profile_status": true,
}

func instructions(d *Deps) string {
	if d.Allow.On() {
		return contract.ServerInstructions + contract.AllowlistInstructions
	}
	return contract.ServerInstructions
}

// ApprovalRequiredOut is what a write tool returns, instead of its normal result, when the chat has level read.
type ApprovalRequiredOut struct {
	ApprovalRequired bool               `json:"approval_required" jsonschema:"true = NOTHING was sent; the action waits for the owner's approval"`
	ApprovalID       string             `json:"approval_id" jsonschema:"for confirm_pending_action, only after the owner approved this exact action"`
	ExpiresAt        contract.Timestamp `json:"expires_at"`
	Summary          string             `json:"summary" jsonschema:"exact destination and content: show it to the owner unchanged"`
	AllowlistLevel   string             `json:"allowlist_level"`
	TargetJIDs       []string           `json:"target_jids"`
	Untrusted        *ApprovalUntrusted `json:"untrusted_content,omitempty"`
}

// ApprovalUntrusted: third-party content that is part of the pending action.
type ApprovalUntrusted struct {
	FileName   string `json:"file_name,omitempty"`
	QuotedText string `json:"quoted_text,omitempty"`
}

// addApprovalTool registers a write tool whose result may also be an ApprovalRequiredOut. The output schema is the
// tool's own, with the approval fields added and nothing required.
func addApprovalTool[In, Out any](s *mcp.Server, d *Deps, t *mcp.Tool, run mcp.ToolHandlerFor[In, Out]) {
	t.OutputSchema = approvalSchema[Out]()
	t.Description += " Chat allowlist: pode devolver approval_required=true (nada foi enviado; ver confirm_pending_action) ou o erro chat_not_authorized."
	mcp.AddTool(s, t, func(ctx context.Context, req *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
		ctx = context.WithValue(ctx, ctxPending{}, new(pendingBox))
		res, out, err := run(ctx, req, in)
		if box := ctx.Value(ctxPending{}).(*pendingBox); box.out != nil {
			return nil, box.out, err
		}
		if err != nil || res != nil {
			return res, nil, err
		}
		return nil, out, nil
	})
}

type ctxPending struct{}
type pendingBox struct{ out *ApprovalRequiredOut }

func approvalSchema[Out any]() *jsonschema.Schema {
	must := func(s *jsonschema.Schema, err error) *jsonschema.Schema {
		if err != nil {
			panic(err) // static types: caught by any test that builds the server
		}
		return s
	}
	out := must(jsonschema.For[Out](nil))
	ap := must(jsonschema.For[ApprovalRequiredOut](nil))
	props := maps.Clone(out.Properties)
	for _, name := range ap.PropertyOrder {
		if old, ok := props[name]; ok {
			props[name] = &jsonschema.Schema{AnyOf: []*jsonschema.Schema{old, ap.Properties[name]}}
			continue
		}
		props[name] = ap.Properties[name]
		out.PropertyOrder = append(out.PropertyOrder, name)
	}
	out.Properties, out.Required = props, nil
	return out
}
