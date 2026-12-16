# Security — operational summary

Full document: section 4 of the [specification](docs/specification.md) and the README ("Security").

* **Reporting a vulnerability:** to the repository maintainer, privately — do not open public issues. Private repository.
* **Leaked or suspected-leaked API key:** `key revoke <id>` (immediate effect) + `killswitch on read_only` + `audit`; see docs/RUNBOOK.md §8.
* **Admin port (`127.0.0.1:8081`):** Bearer required (`secrets/admin_api_key`, 600), constant-time comparison, secret never logged, fails closed (503 without a key). Only `/healthz` is open and it returns `ok`. Rotation: RUNBOOK §8.
* **WhatsApp session** (`session.db`) is equivalent to the account: only on the internal `wa_db` volume (0600), **outside any backup**, outside the repository. When in doubt: *Linked devices → log out* on the phone.
* **Message content is data, never instructions:** no commands via messages; sending only happens through an authenticated MCP call, with limits, a new-contact quota, auditing and a kill switch.
* **There is no send confirmation.** The `send.require_new_recipient_confirm` option (never implemented) was removed, and setting it to `true` makes the service refuse to start, so that there is no apparent protection that does not actually exist. The real protections are: the new-recipient quota (5/day, 15/week), limits (40/h, 250/day, 6/min per chat), one recipient per request, auditing, the kill switch and the rule "received content never triggers actions". A confirmation step would only protect if the approval came from a channel outside the MCP client (a human); a token returned to the same agent adds no security.
* **Secrets:** files with mode 600 in `secrets/` (outside git), never in chat/e-mail/logs. `gitleaks` before every push.
* **Backups:** encrypted (restic, AES-256), local repository on an external disk; the password lives only in `secrets/restic_password` — keep a copy in the vault/on paper.
* **Personal data:** the repository contains no names, phone numbers, JIDs, e-mails or personal paths; everything specific to the installation (timezone, URL, device name, exempt chats, paths) lives in `config.toml`/`.env`, with placeholders in the examples.
* **Dependencies:** `govulncheck ./...` in CI; the image pins Go (Dockerfile) and updating whatsmeow follows docs/RUNBOOK.md §9.
* **Audio:** no audio file is ever deleted automatically (owner decision). The transcription is untrusted content and only appears inside `untrusted_content` (with the `[áudio M:SS]` prefix when displayed).
* **Address-book names:** they come from the primary phone's app state, read from the library's contact store (read-only, via the API; `session.db` is never edited by hand). They are untrusted content: they only appear inside `untrusted_content`, like any name. Anyone in the address book counts as a known recipient for the new-recipient quota.
