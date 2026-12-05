# Relatório — Etapas 0 e 1 (05/12/2026)

Implantação: Mac Mini (Docker Desktop 29.8.1, arm64), `~/wa-mcp` (clone do repo), dados em `~/wa-mcp-data`.
MCP: `https://wa-ri80wkgs6b.marmottajr.com.br/mcp` (túnel Cloudflare `wa-mcp`, id `f05061b4-…`).

## Etapa 0 — critérios de aceitação

| # | Critério | Resultado |
|---|---|---|
| 1 | `get_connection_status` por HTTPS no hostname real com a chave; errada/expirada/revogada → 401; revogação < 5 s | ✅ 200 com chave; 401 sem chave, chave errada, expirada (teste unitário) e revogada; revogação efetiva em 0,15 s |
| 2 | `docker compose up` do zero em duas máquinas; uid 10001; rootfs read-only; só `127.0.0.1:8081` | ✅ Mac Mini (uid 10001, read-only, `cap_drop ALL`, só `127.0.0.1:8081`). ⚠️ Linux: só o build da imagem amd64 na CI (GitHub Actions); `compose up` numa Linux de teste ainda por fazer |
| 3 | Nenhum segredo no repo nem na imagem | ✅ gitleaks (local e CI) limpo; `docker history` sem segredos; segredos só em `~/wa-mcp/secrets` (600) |
| 4 | URL assinada expira (403), `Range`, adulterada → 403; `PUT /u/{id}` recusa excesso e content-type | ✅ pelo túnel: 200 / 206 / 403 adulterada / 403 após TTL / uso único 200→403; upload 415 / 413 / 204 |
| 5 | Rotação de chave com sobreposição ponta a ponta | ✅ antiga e nova válidas durante a sobreposição; antiga 401 após revogação; nova continua 200 |
| 6 | Driver SQLite e SDK MCP documentados com evidência | ✅ `docs/DECISIONS.md` (modernc.org/sqlite + go-sdk v1.9.0) |

Testes: unitários (HMAC/tokens, escopos, limites, força bruta), contract test MCP com cliente go-sdk sobre
`httptest`, fuzz dos parsers de token, reinício do contentor com estado mantido no volume. CI verde.

## Etapa 1 — resultado (05/12/2026, Mac Mini)

Causa do problema pós-QR: `Adapter.Connect` cancelava o `context` logo após ligar e o whatsmeow liga a vida do
socket a esse contexto → ciclo `disconnected` (corrigido em `9ef3045`; ver DECISIONS §14).

| # | Critério | Resultado |
|---|---|---|
| 1 | Emparelhar; 5 reinícios sem novo QR | ✅ emparelhado (QR às 12:42 BRT); 5 `docker compose restart` seguidos → sempre `online` em ≤ 2 s de polling, `pairing_window_open=false`, pasta `pair/` vazia, sem QR; mais 3 recriações (migração/build) com a mesma sessão |
| 2 | Corte de rede 10 min → reconecta sem ciclo apertado, sem perder mensagens | ✅ contentor sem rede 16:16:50–16:26:50Z: 17 `keepalive_timeout` (~1 a cada 35 s, sem laço de reconexão); 4 s após repor a rede: `disconnected`→`connected`, `offline_sync_completed count=6` (mensagens ocorridas durante o corte entregues pela fila do WhatsApp). Nota: durante o corte o supervisor só regista os timeouts; ligação refeita quando a rede volta (aceitável) |
| 3 | `kill -9` durante histórico → sem perdas nem duplicados | ✅ `docker kill -s KILL` logo após reinício (histórico a chegar): `PRAGMA integrity_check=ok`, `raw_events` 144 = 144 `payload_sha256` distintos, 67 lotes e 67 blobs em disco antes e depois (igual), arranque seguinte sem erro de lock e com a mesma sessão. Nota: o Docker não rearranca um contentor terminado com `docker kill` (política `unless-stopped`); um crash real/OOM rearranca |
| 4 | Duas instâncias → `StreamReplaced` → a segunda para | ✅ parcial: lockfile (testado no Mac Mini); `StreamReplaced` com adapter falso |
| 5 | Relatório do history sync; DESKTOP vs padrão | ✅ ver abaixo. Decisão: manter `PlatformType=DESKTOP` + `RequireFullSync` (entrega FULL desde 2018; o valor por omissão não foi testado porque exigiria novo pareamento) |
| 6 | Zero mensagens enviadas | ✅ estrutural (`WAAdapter` sem métodos de envio) |
| 7 | `ClientOutdated`/`LoggedOut`/`TemporaryBan` → kill switch | ✅ adapter falso |

### History sync (primeiro lote de entrega, ~12:49–12:59 BRT)
29 lotes na 1.ª ligação: INITIAL_BOOTSTRAP 880 msgs (400 chats), RECENT 9 lotes / 41.365 msgs, FULL 16 lotes /
80.000 msgs → **122.245 mensagens em 402 chats únicos (84 grupos)**, mais antiga 23/02/2018, mais recente 05/12/2026;
por ano: 2023 2.006 · 2024 21.795 · 2025 31.918 · 2026 66.520 (antes de 2023 só 6). Cada reconexão voltou a trazer
lotes FULL adicionais (após as reconexões e testes: 67 blobs, ~312 mil mensagens contando repetidas entre lotes);
a deduplicação por chave natural é feita na Etapa 2.

## Migração para o disco externo (Dock)
Ver DECISIONS §15–17. Copiados `media raw snapshots uploads pair control` com `rsync` + verificação SHA-256 dos
32 ficheiros (idênticos). Bancos vivos no volume `wa_db` (disco interno). Cópia antiga mantida em
`~/wa-mcp-data` (interno) e cópia de segurança dos bancos em `~/wa-mcp-premigration` (interno, 700/600).
Sentinela em `$DATA_DIR/control/.wa-mcp-volume`; testado: sem ficheiro/ID errado → `up.sh` recusa (78), compose
recusa (bind inexistente), binário recusa (78); sentinela removido com o serviço a correr → termina (78) em ≤ 15 s e
não rearranca até o disco estar OK.
