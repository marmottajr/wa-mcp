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

## Etapa 1 — estado (até ao QR)

| # | Critério | Estado |
|---|---|---|
| 1 | Emparelhar; 5 reinícios sem novo QR | ⏳ QR pronto (`~/wa-mcp-data/pair/qr.png`), à espera do Marcio |
| 2 | Corte de rede 10 min → reconecta sem ciclo apertado | ⏳ depois do emparelhamento (supervisor e backoff testados com adapter falso) |
| 3 | `kill -9` durante histórico → sem perdas nem duplicados | ⏳ depois do emparelhamento (SynchronousAck + dedupe por chave natural testados) |
| 4 | Duas instâncias → `StreamReplaced` → a segunda para | ✅ parcial: lockfile impede 2.ª instância no mesmo volume (testado no Mac Mini); `StreamReplaced` testado com adapter falso |
| 5 | Relatório do history sync; decisão DESKTOP vs padrão | ⏳ depois do emparelhamento (perfil DESKTOP + RequireFullSync configurados) |
| 6 | Zero mensagens enviadas | ✅ estrutural: `WAAdapter` sem métodos de envio |
| 7 | `ClientOutdated`/`LoggedOut`/`TemporaryBan` → kill switch automático + alerta | ✅ testado com adapter falso |
