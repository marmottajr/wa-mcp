# Relatório da Etapa 3 — MCP de leitura e média para o agente

Data: 05/12/2026 (~14:50 BRT). Produção: commit `4c3ac1e`. Teste pelo **URL público** (Cloudflare Tunnel) com a chave
**agent-prod** (lida de `secrets/client_api_key`, nunca impressa) via `deploy/scripts/e2e-read.py`, que só imprime metadados
e falha se algum texto livre aparecer fora de `untrusted_content`.

## Ferramentas (17)
`get_connection_status`, `list_chats`, `get_chat`, `search_contacts`, `get_contact`, `list_groups`, `get_group_info`,
`list_messages`, `get_message`, `get_message_context`, `search_messages`, `get_updates`, `get_archive_stats`,
`request_history_backfill` (desligada por defeito), `get_media`, `redownload_media`, `get_transcription`.
Documentação gerada dos schemas: `docs/MCP-TOOLS.md`. Latências pelo túnel: ~120–330 ms (inclui rede).

## Critérios de aceitação

| # | Critério | Resultado |
|---|---|---|
| 1 | Listar chats, 200 mensagens paginadas, filtros, pesquisa, contexto, imagem + PDF + áudio, inline < 512 KiB | ✅ 4×50 = 200 refs únicas = `limit=200`; filtros tipo/remetente/data; FTS; contexto; imagem (jpeg 85 KB), PDF (79 KB), áudio (ogg/opus 46 KB) descarregados com tamanho exato; inline base64 OK. |
| 2 | URL expirada/adulterada → 403; `Range`; `single_use` | ✅ adulterado 403; Range 0-99 → 206 (100 bytes); `single_use` 1.ª 200 / 2.ª 403. Expiração por TTL coberta em testes (Etapa 0). |
| 3 | `mcp_denied` invisível em tudo | ✅ testes (pesquisa, `get_updates`, contactos, participantes de grupos) + ao vivo: `wa-mcp chat deny` → `chat_denied` em `get_chat`/`list_messages`, ausente de `list_chats`/`search_contacts`; `chat allow` repôs. |
| 4 | Schemas estáveis, erros tipados, cursores estáveis | ✅ golden test (`internal/httpd/testdata/tools.golden.json`); `not_found`, `invalid_argument`, `chat_denied`, `rate_limited`; cursores keyset (ts, id) estáveis com inserções. |
| 5 | `get_updates` 24 h sem lacunas | ⏳ lógica testada (sequência monotónica + deteção de lacuna); a verificação de 24 h com o agente a fazer *polling* real fica a correr. |
| 6 | Leitura marcada como não confiável; sem texto em logs | ✅ cada resposta tem `notice` e todo o texto livre (nomes, texto, legendas, ficheiros, transcrições, excertos, sondagens, vCards) dentro de objetos `untrusted_content` por item (em vez de uma flag global `untrusted_content:true` — mais preciso). Argumentos `query` redigidos em `tool_calls`; logs sem conteúdo (ver relatório 2). |
| 7 | Temporárias/ver-uma-vez/apagadas marcadas; exclusão sem redeploy | ✅ `flags.ephemeral`, `view_once`, `revoked`; `wa-mcp chat deny|allow|denied` tem efeito imediato. |
| — | Desempenho `list_messages` p95 < 100 ms em chat com 200 k | ✅ **p95 14 ms** (`WA_MCP_PERF=1 go test ./internal/httpd -run Perf`). |

## Notas
- `get_transcription` transcreve a pedido (60/h, `wait_seconds` ≤ 60) qualquer áudio já descarregado, incluindo histórico.
- `redownload_media` ignora o limite de 7 dias (pedido explícito ao telemóvel, 30/h).
- `request_history_backfill` só com `WA_MCP_BACKFILL_ENABLED=true`: provoca atividade no telemóvel.
- Cuidado ao usar `chat deny` com o agente a fazer *polling*: os eventos desse chat durante a janela são saltados (por desenho).
