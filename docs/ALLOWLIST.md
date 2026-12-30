# Chat allowlist and two-step approval

An optional, per-installation list of the chats an agent may be notified about and write to. It is **off by default**;
while it is off, webhooks, sending and the MCP tool list are exactly the same as without the feature.

All names, numbers and group IDs in this document are fictional.

## Levels

| Level | Webhook notifications | Write tools |
|---|---|---|
| none (not listed) | not sent | refused with `chat_not_authorized`; nothing is staged |
| `read` | sent, with `"allowlist_level":"read"` | staged: nothing is sent until `confirm_pending_action` |
| `auto` | sent, with `"allowlist_level":"auto"` | run immediately |

**Read tools are never filtered.** Every message is still archived, and `list_messages`, `search_messages`,
`get_updates` and the other read tools work for every chat. To hide a chat from MCP, use `wa-mcp chat deny`; that list
is separate and takes precedence.

## Configuration

```toml
[allowlist]
enabled            = false   # env WA_MCP_ALLOWLIST_ENABLED
approval_ttl_hours = 24      # 1-168; env WA_MCP_ALLOWLIST_APPROVAL_TTL_HOURS
```

Environment variables override the file; an empty variable counts as unset. An invalid value stops the service from
starting, so a typo cannot silently disable the protection. Changing these settings needs a restart. Changing the
*list* does not.

Add your chats before enabling it: with an empty list no chat triggers a webhook or can be written to, except your own.

## Managing the list

The list can only be changed with the local CLI. No MCP tool can modify it.

```sh
docker compose exec wa-mcp /wa-mcp allowlist add "+1 555 000-0002" --label "Example Friend"     # level read
docker compose exec wa-mcp /wa-mcp allowlist add 120363000000000001@g.us --level auto --label "Example Group"
docker compose exec wa-mcp /wa-mcp allowlist set +15550000002 --level auto
docker compose exec wa-mcp /wa-mcp allowlist remove +15550000002
docker compose exec wa-mcp /wa-mcp allowlist list
```

* Phone numbers use the international format `+<country code><number>`; spaces, hyphens, dots and parentheses are
  removed. `<digits>@s.whatsapp.net` and `<id>@g.us` are accepted too. `@lid` is not: use the phone number.
* `add` refuses a chat that is already listed (use `set`). `set` without `--label` keeps the current label.
* Labels are visible to the agent through `get_chat_authorization`.
* Changes are written to `archive.db`: they apply immediately, survive restarts and are part of the backups. Each one
  is recorded in the `allowlist_audit` table.

## Matching

* **Groups** match by their exact JID. Listing a group covers messages from any participant and writes to that group.
  It does not cover direct chats with its participants.
* **People** match their direct chat only. Listing a person never covers a group they belong to.
* **LID.** WhatsApp may identify a person by an `@lid` instead of a phone number. It is resolved with the mapping
  wa-mcp has already collected. An unresolved LID counts as not listed, so the first messages of a listed person can go
  unnotified if WhatsApp has not revealed their number yet. If a LID maps to several numbers, all of them must be
  listed and the strictest level applies.
* **Brazilian ninth digit.** `+55 <area code> 9XXXXXXXX` and `+55 <area code> XXXXXXXX` are the same mobile line when
  the eight-digit part starts with 6-9. For example, `+5511960000001` also matches `551160000001`. Landlines (2-5),
  other countries, other area codes and different numbers never match this way.
* **Your own chat** is always `auto`.
* `send.exempt_chats` only lifts rate limits. It does **not** bypass the allowlist.

## Webhooks

The level is checked when an event is queued (`message_new` and `audio_transcribed`) and again before every delivery
attempt:

* if the chat was removed meanwhile, the row becomes `state='dropped'`, `last_error='chat_not_authorized'` and no
  request is made;
* if its level changed, `allowlist_level` is updated before the request is signed;
* if the list cannot be read, the event waits (`allowlist_unavailable`) and is neither delivered nor lost.

Listing a chat later does not queue its older messages. `get_updates` is pulled by the agent and is not filtered.

## Writes

| Tools | Chats that must be listed |
|---|---|
| `send_text`, `reply_to_message`, `react_to_message`, `edit_message`, `send_media`, `send_voice_note_audio`, `send_voice_note_tts` | the destination chat |
| `group_add_participants` | the group **and** every participant being added |
| `group_create` | every participant |
| `group_remove_participants`, `group_promote_admins`, `group_demote_admins` | the group |
| `group_set_name`, `group_set_description`, `group_set_photo`, `group_remove_photo`, `group_get_invite_link`, `group_reset_invite_link` | the group |
| `mark_as_read` | the chat, at level `auto` only |
| `set_profile_photo`, `set_profile_name`, `set_profile_status` | none: they change only the connected account |

With several chats, the strictest level applies.

* `mark_as_read` is ephemeral: approving a read receipt hours later makes no sense. At level `read` it returns
  `approval_not_supported_for_read_level`.
* The `set_profile_*` tools are writes without a target chat, so they work with an empty list and never ask for approval.
  What protects them is the separate `profile` scope, the kill switch and their own limit.
* `group_create` without participants always needs approval. A new group is not listed automatically.
* This server has no tools for forwarding, deleting, polls or typing indicators. If one is added, it refuses to run
  while the allowlist is enabled until it is classified, and the tests fail.

### Two-step approval

1. A write tool called for a `read` chat sends nothing and returns:

   ```json
   {
     "approval_required": true,
     "approval_id": "apr_0123456789abcdef",
     "expires_at": "…",
     "summary": "…exact destination and content…",
     "allowlist_level": "read",
     "target_jids": ["15550000002@s.whatsapp.net"]
   }
   ```

2. The agent shows the summary to the owner and waits for an explicit answer.
3. The agent calls `confirm_pending_action` or `cancel_pending_action` with the `approval_id`.

Four tools exist only while the allowlist is enabled:

| Tool | Purpose |
|---|---|
| `get_chat_authorization` | level of a chat; use it before trying to write |
| `list_pending_actions` | actions waiting for approval |
| `confirm_pending_action` | run a stored action once |
| `cancel_pending_action` | discard a stored action |

What confirming does:

* It runs exactly what was stored. The only input is the `approval_id`; other content needs a new approval. Media is
  copied when the action is staged and verified by SHA-256 before sending.
* It runs at most once. A second or concurrent confirmation returns `approval_already_resolved`.
* It checks the list again. If a chat was removed, the approval becomes `rejected` and nothing is sent.
* It returns `approval_expired` after the deadline. An edit also expires when WhatsApp's 15-minute edit window closes.
* Rate limits, the new-recipient quota and the kill switch still apply. If one of them, or a lost connection, stops the
  action **before** it reaches WhatsApp, the approval stays pending and can be confirmed again.
* If WhatsApp fails or times out **during** the send, the approval is used up, because the message may have been
  delivered. Check the chat before creating another one.

The API key must have the scope of the original tool (`send` or `groups`) to confirm or cancel. At most 100 approvals
can be pending. `dry_run` never stages anything.

## Audit and status

* `send_audit.auth_mode` is `auto` or `approved`, with the `approval_id` for approved actions. It is empty while the
  allowlist is off. `wa-mcp audit` shows both columns when it is on.
* `get_connection_status` and the admin `/status` add `allowlist_enabled`, `allowlist_count`, `allowlist_read_count`,
  `allowlist_auto_count` and `pending_approvals_count` when it is on.
* `pending_approvals` keeps the text of staged messages, including cancelled and expired ones, in `archive.db`.
  Media copies are deleted once the action is resolved.

## Security guarantees and limits

Guaranteed by the server:

* **Fail-closed.** An empty or unreadable list, a database error, an unknown kind of chat or an unresolved LID all
  mean "not listed".
* **One enforcement point.** The check sits in front of the only two code paths that reach WhatsApp, and is repeated
  right before sending, after any wait in the queue.
* **No remote changes.** Neither MCP tools nor received messages can change the list.

**Not** guaranteed: the server cannot tell whether the owner really approved. `confirm_pending_action` is called by the
same MCP client that staged the action, so level `read` depends on the agent asking first. It prevents accidental and
unreviewed sends by a cooperative agent; it does not stop a compromised or manipulated one. For a hard barrier:

* leave the chat off the list, which blocks writes whatever the agent does; or
* make the MCP client ask a person before each `confirm_pending_action` call.
