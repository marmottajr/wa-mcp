# Decisões e relatório dos spikes

## Decisões finais do Marcio (05/12/2026, sobrepõem-se à especificação)

| Tema | Spec | Decisão do Marcio | Onde fica no código |
|---|---|---|---|
| Plataforma | Docker no Mac Mini | Igual; portável (compose + volumes) | `compose.yaml`, `Dockerfile` |
| Exposição | Tunnel + Bearer; Access opcional | Igual; subdomínio aleatório; Access opcional (não ativado) | túnel `wa-mcp`, hostname `wa-ri80wkgs6b.marmottajr.com.br` |
| Período só-leitura | ≥ 7 dias | **Sem** período só-leitura | Etapa 4a quando pronta |
| Confirmação | `confirm_new_recipient` | **Sem** confirmação por envio, nem para contacto novo | `send.require_new_recipient_confirm=false` |
| Limites | opção A | **40/h, 250/dia, 6/min por chat**; 1 destinatário/pedido; auditoria; kill switch | `[send]` |
| TTS / nota de voz | Piper | **Fase 2** — nada de Piper/TTS agora; `send_voice_note_audio` também adiado (ver abaixo) | serviço `piper` removido do compose |
| Grupos | — | Incluídos; history sync + tudo daqui para a frente | — |
| Retenção | Pergunta 4 | Guardar tudo (temporárias, view-once, apagadas) marcado; **status/stories nunca** | `[archive]`, `raw.Excluded` |
| Backup | SSD + R2 | **Só disco do Mac Mini**, sem nuvem | Etapa 5 |
| Acesso da Donna | Pergunta 7 | Total, com lista de exclusão pronta (`chats.mcp_denied`) | Etapa 3 |
| macOS | — | FileVault ligado; não mexer em energia/segurança | nada é alterado no host |

## Decisões técnicas (DevForge)

1. **Driver SQLite: `modernc.org/sqlite` em vez de `mattn/go-sqlite3`** (spike b). Evidência:
   `internal/store/sqlite/db_test.go` (DDL completo da spec + FTS5 `unicode61 remove_diacritics 2`:
   "acao" encontra "ação", prefixos e frases) e `internal/wa/whatsmeow/adapter_test.go` (`sqlstore.NewWithDB`
   com dialeto `sqlite`, FKs ligadas, tabelas criadas). Vantagem: binário sem CGO → build multi-arch trivial
   e imagem distroless sem libc. Reavaliar desempenho na Etapa 2 (critério p95 < 150 ms em 500 k mensagens).
2. **SDK MCP: go-sdk v1.9.0**, `Stateless: true`, `JSONResponse: true` (respostas `application/json`, mais
   simples atrás do túnel). Contract test com o cliente go-sdk real sobre `httptest`
   (`internal/httpd/httpd_test.go`). Spike (a) com o cliente real da Donna: é o teste E2E pelo URL do túnel.
3. **Autenticação** com o middleware `auth.RequireBearerToken` do go-sdk + verificador próprio (HMAC+pepper) +
   bloqueio de força bruta por IP; `key_id` e escopos chegam às ferramentas por `TokenInfo`.
4. **Migrações:** runner próprio embutido (`schema_migrations`), só para a frente, em vez de `goose`
   (menos dependências; mesmo comportamento).
5. **Reconexão:** `EnableAutoReconnect=false` na biblioteca; o supervisor faz backoff exponencial com jitter
   2 s → 5 min e *reset* após 10 min estável. `SynchronousAck=true`: o ack ao WhatsApp só sai depois de o
   evento estar gravado (sem perdas em `kill -9`). Dedupe em `raw_events` por chave natural
   (tipo|chat|remetente|id) → reentregas não duplicam.
6. **Emparelhamento:** só com janela aberta localmente (`pairing-window`, máx. 1 h). O QR é renovado a cada
   rotação (`pair/qr.png` + `qr.json` com `expires_at`); ao esgotar um ciclo de códigos, reabre outro enquanto
   a janela estiver aberta. Alternativa por código de telefone (`pair-code`). `get_pairing_qr` via MCP
   continua desligado (`allow_remote_pairing=false`).
7. **Perfil do dispositivo:** `PlatformType=DESKTOP`, `RequireFullSync=true`, limites de history sync no máximo
   (3650 dias / 10 GB); nome "Arquivo Marcio — Mac Mini". O relatório de quanto histórico chegou é feito
   depois do emparelhamento (critério 5 da Etapa 1).
8. **Etapa 1 sem envio, estruturalmente:** a interface `WAAdapter` não tem métodos de envio de mensagens.
   Única exceção técnica: o pedido de recuperação de app-state (`BuildAppStateRecoveryRequest`) é uma
   *peer message* para o próprio telemóvel (invisível, limitada a 1×/h por coleção), exigida pela spec.
9. **`send_voice_note_audio`** fica também para a fase 2: depende da cadeia ffmpeg→ogg/opus+forma de onda,
   que é a mesma da TTS; adiar tudo junto evita meia-implementação.
10. **Transcrição:** whisper.cpp (`ggml-small-q5_1`, pt) num contentor próprio em rede interna — dentro do
    Docker do Mac não há Metal/GPU; whisper.cpp tem NEON otimizado e não precisa de Python. `medium` fica como
    opção de config se a qualidade do `small` não chegar (≈3× mais lento em CPU). Não se reutiliza o
    contentor `rhasspy/wyoming-whisper` que já existe no Mac Mini, para manter a portabilidade.
11. **Disco:** o Mac Mini tinha 94 % do disco ocupado (≈12 GiB livres) em 05/12/2026 — a média e o
    history sync podem encher o disco. A pausa de média com disco ≥ 95 % é critério da Etapa 2; até lá,
    vigiar.

## Spikes da Etapa 0

| Spike | Resultado |
|---|---|
| (a) go-sdk v1.9.0 com o cliente MCP real da Donna | Contract test go-sdk ↔ go-sdk ✅; E2E pelo túnel com `curl` ✅ (initialize negociou `2025-06-18`; tools/list; tools/call). Falta só a Donna ligar o cliente dela com a chave. |
| (b) `mattn` vs `modernc` com FTS5 + `sqlstore.NewWithDB` | `modernc` ✅ (ver acima). `mattn` não testado: só seria preciso se `modernc` falhar no desempenho. |
| (c) Piper → ffmpeg → ogg/opus | **Não feito** — TTS adiado para a fase 2 por decisão do Marcio. |
| (d) SQLite WAL em volume nomeado vs *bind mount* | Regra mantida (volume nomeado); teste de carga comparativo fica para a Etapa 2 (com dados reais). |

12. **Worker catch-all na zona `marmottajr.com.br`:** a zona tem a rota `*/*` → Worker `mz-router`, que
    respondia "Host não configurado" ao hostname do túnel. Foi criada uma rota **sem script** só para
    `wa-ri80wkgs6b.marmottajr.com.br/*` (o mesmo padrão já usado para zelda/quantorende/…), para o tráfego ir
    direto ao túnel. Se o hostname mudar, repetir a exclusão.
13. **Horas nos ficheiros de emparelhamento** (`qr.json`) em UTC (RFC 3339 com `Z`): a imagem distroless não
    traz tzdata; o fuso de apresentação (Europe/Lisbon) entra nas respostas MCP a partir da Etapa 3.
