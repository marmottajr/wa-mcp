# Relatório da Etapa 2 — ingestão, média, 2b transcrição, 2c webhook

Data: 05/12/2026 (fecho às ~14:50 BRT). Produção no Mac Mini (Docker), sessão WhatsApp original (sem novo emparelhamento).
Commits relevantes: `ad4d7f7`/`f4f16df` (notificações de sync), `7a3e9af`/`1ba0082` (logs redigidos, dump natural),
`bc13c45`, `cf70593` (reprocess), `1f7220b` (média/transcrição), `4c3ac1e` (fecho da Etapa 3).

## Números corrigidos (substituem os da Etapa 1)

O relatório 0-1 estimava **122.245 mensagens** a partir dos primeiros lotes de history sync. Depois da ingestão completa
de todos os lotes (deduplicados pela chave natural), o arquivo tem:

| Métrica | Valor |
|---|---|
| Mensagens | **447.544** |
| Chats | 402 (318 DM, 84 grupos) — 0 chats `@lid` por fundir |
| Contactos | 3.513 |
| Reações | 28.570 |
| Ver-uma-vez / temporárias / apagadas (marcadas, guardadas) | 150 / 138 / 1.763 |
| Média total | 63.095 — `done` 3.272 · `expired` 59.741 (todas `media_gone` no CDN) · `not_available` 71 · `failed` 6 (reenfileiradas) · `pending` 5 |
| Transcrições | 1 (pedido explícito, nota real de 19 s, `pt`, modelo small q5_1) |

## Critérios de aceitação

| # | Critério | Resultado |
|---|---|---|
| 1 | Contagem por chat coerente com o telemóvel (amostra de 10) | ⏳ **precisa do Marcio**: só dá para comparar a olho no telemóvel. Contagens por chat disponíveis via `get_archive_stats(chat_jid)`. |
| 2 | 100 % da média com `message_media` + `download_jobs`; ≥ 95 % dos últimos 90 dias em `done` | ✅ 100 % com job. ❌ **90 dias: 30,8 %** (2.123 done, 4.760 expired) · **7 dias: 98,8 %**. Causa: o CDN do WhatsApp já apagou os ficheiros com mais de ~2 semanas; recuperá-los exige *media retry* ao telemóvel, que limitei a ≤ 7 dias e 1 pedido / 2 min para não gerar notificações/carga no telemóvel (§30). **Decisão do Marcio** (ver abaixo). |
| 3 | `reprocess` reproduz exatamente as tabelas derivadas | ✅ Num contentor à parte (`docker compose run --rm --no-deps wa-mcp reprocess`), sobre cópia: 536 itens em 1 min 40 s, 447.544 mensagens, 0 erros; **16/16 tabelas idênticas** pelo dump natural (0 linhas só-antes / só-depois). |
| 4 | Edições, revogações, temporárias/ver-uma-vez, reações, recibos, `from_me`, sem status | ✅ testes `TestOutOfOrderEdit`, `TestEphemeralViewOnceRevokedKept`, `TestReceiptsStatus`, `TestStatusExcluded`, `TestDMReactionTargetChat`, `TestHistoryEditWithoutOriginal`; dados reais acima. |
| 5 | Sem duplicação `@lid` × número | ✅ 0 chats `@lid`; fusão imediata ao chegar o mapeamento (`TestLIDMerge`). Verificação das 24 h fica no relatório 3. |
| 6 | FTS: acentos, prefixos, frases, p95 < 150 ms em 500 k | ✅ `TestFTSPerf`: p95 81 ms em 500 k sintéticas; "acao" ↔ "ação", prefixo e frase cobertos. |
| 7 | Idempotência / ordem / `kill -9` | ✅ `TestOrderIndependence` (25 permutações), `TestLiveAndHistoryDedupe`; transações curtas + chave natural. Não fiz um `kill -9` real em produção (risco para a sessão); vários reinícios a meio da ingestão sem duplicados. |
| 8 | Disco ≥ 95 % → média pausa, texto continua, alerta | ✅ `TestDiskFullPauses`. |
| — | Recuperação de `AppStateSyncError` | ✅ implementada no adaptador (`BuildAppStateRecoveryRequest`). |

### 2b transcrição
- Fim-a-fim **por pedido explícito pelo URL público**: ✅ nota de voz real de 19 s → `done`, `pt`, 397 caracteres, entra no FTS.
- Fim-a-fim **automático ao vivo**: ⏳ ainda não chegou nenhuma nota de voz recebida desde que o serviço está ativo
  (0 `ptt` recebidos ao vivo desde as 14:00 BRT). O caminho está coberto por `TestDownloadCASAndTranscriptionQueued`;
  confirmo na primeira nota real.

### 2c webhook
Implementado com outbox e HMAC. Em 05/12/2026 o webhook foi **ligado** para a Donna (`WA_MCP_WEBHOOK_URL`, `X-Hub-Signature-256`, `muted`/`archived`; sem `from_me`). Ver decisão 63 e docs/SCOPE-ADDITIONS.md.

## Correções feitas no fecho
- **Logs**: o registo do whatsmeow passou por um filtro que redige texto entre aspas (`"<redigido>"`) e números com 7+ dígitos (`…1234`), e o nível passou de INFO para WARN. Os logs HTTP só têm método, caminho (tokens `/m/` substituídos por hash), estado e latência.
- **Reprocess**: o `ResetDerived` estava quadrático por verificações de FK sem índice (`messages.quoted_message_id`); passa a correr com `foreign_keys=OFF` na cópia. A saída vai para o volume `wa_db` (o *bind mount* de snapshots no macOS é demasiado lento para SQLite).
- **Média**: 6 falhas `database is locked` ao gravar passam a ser repetidas; as antigas foram reenfileiradas no arranque.

## Decisão pendente do Marcio — cobertura de média 8–90 dias
1. **Manter como está** (recomendado): média recente (≤ 7 dias) recupera-se sozinha; para mais antiga a Donna usa `redownload_media` só quando precisar (pede ao telemóvel, 30/h).
2. **Recuperação lenta em massa** dos ~4.760 itens de 8–90 dias: ~1 pedido / 2 min ≈ 7 dias contínuos, com o telemóvel a ter de responder a cada pedido (pode gerar atividade/notificações).
