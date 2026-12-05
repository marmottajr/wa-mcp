# Etapa 5 — Operação e endurecimento (05/12/2026)

## Entregue
| Área | O que ficou | Onde |
|---|---|---|
| Backup do banco | `wa-mcp snapshot` (`VACUUM INTO`, integrity_check, contagens de 46 tabelas, zstd, manifesto sha256); nunca copia o WAL vivo | `internal/backup`, `cmd/wa-mcp/stage5.go` |
| Backup restic | contentor `restic/restic:0.20.0` sem rede; repositório único em `/Volumes/Dock/wa-mcp-backup/restic-repo`; tags `db` e `files`; sem nuvem | `deploy/scripts/{backup,restic,lib-backup}.sh` |
| Retenção | db 7d/8s/24m/5a; files + 24 horários; `forget --prune`; `check` 5 % mensal | `backup.sh` |
| Agendamento | 4 LaunchAgents do utilizador (diário 04:00, média :17, drill mensal, vigilante 5 min) | `install-launchd.sh` |
| Teste de restauro | `restore-drill.sh`: restauro completo para volume Docker novo, contentor sem rede, `verify-restore` | OK em produção (≈ 20 s) |
| Restauro real | `restore.sh --apply` (nunca apaga; `--overwrite never`) | testado em volume descartável |
| Alertas | tabela `alerts` + `alerts.jsonl` + monitor 60 s; 20 códigos; expostos em `get_connection_status`/`get_archive_stats` + notificações macOS | RUNBOOK §1 |
| Pausa de média | ≥ 95 % pausa, < 93 % retoma, alerta persistente; teste do ciclo | `internal/media` |
| Rotação de chaves | documentada e verificada (restic: add/swap/remove num repositório de ensaio) | RUNBOOK §8 |
| Runbook | re-parear, kill switch, exclusão, restauro, disco cheio, atualização do whatsmeow | RUNBOOK + README |
| Pendentes fechados | índice `ix_msg_quoted_id` (migração 0006, schema 6); `compose up` do zero (`fresh-up-test.sh`) | — |

## Verificações (todas feitas)
* `go vet`, `gofmt`, `go test -race ./...` verdes; gitleaks limpo antes de cada push.
* Produção: backup full (≈ 23 s na 1.ª vez), files, check, drill (46 tabelas, FTS 20/20, média 200/200, 1802 ficheiros), kickstart do job diário pelo launchd, persistência de alertas entre reinícios, caminho de falha (sentinela errada → alerta `backup_failed` em < 60 s → resolve com o backup seguinte), `e2e-read` sem falhas, `get_connection_status` sem alertas, 410 GiB livres na média.
* `fresh-up-test.sh` (clone limpo, projeto isolado, stub): healthy, MCP autenticado, snapshot → restore → verify; limpeza total.
* `govulncheck`: 1 achado na stdlib (GO-2026-6859, net/http) na toolchain **da caixa** (go1.27.3). A imagem de produção compila com `golang:1.27.4` (fixado no Dockerfile), que já traz a correção → produção não afetada.

## Reinícios da produção na Etapa 5
2 (18:21 e 18:29 WET): schema/serviço e correção da leitura de espaço livre. Docs/scripts não exigem reinício.

## Cópias antigas (apagadas em 05/12/2026, 16:36 BRT, America/Sao_Paulo, por decisão do Marcio)
| Item | Tamanho | Nota |
|---|---|---|
| `~/wa-mcp-data` | 23 MB | dados internos antigos (pré-migração para volume) |
| `~/wa-mcp-premigration` | 28 MB | **contém `session.db`** |
| `~/wa-mcp-prestage2` | 82 MB | **contém `session.db`** |
| `~/wa-mcp-config.toml.pre-stage4`, `~/wa-mcp-env.pre-migration.bak` | 4 KB cada | configs antigas |
| `~/wa-reprocess-*.log`, `~/wa-reprocess.ts` | ≈ 20 KB | restos de um reprocessamento |
| `~/wa.bundle` | 400 KB | bundle git de transporte (recriado a cada deploy) |
| volume Docker `guardtest_wa_db` | 0 B | vazio |
| imagem `wa-mcp-whisper:dev` | 1,09 GB | **mantida** (em uso) |
| `~/wa.bundle` | 410 KB | **mantido** (transporte git) |

Confirmação antes de apagar: nenhum contentor montava estes caminhos; `~/wa-mcp-data` e `/Volumes/Dock/wa-mcp-data` tinham dispositivo/inode diferentes; o `archive.db`/`session.db` vivos estavam no volume `wa-mcp_wa_db` (disco interno); a média viva no Dock. Produção saudável depois. Volume `guardtest_wa_db` estava vazio e sem contentores.

## Decisões do Marcio (aplicadas na mesma noite)
1. Senha do restic: guarda ele; ficheiro intocado.
2. Backups só no Dock; sem segundo destino.
3. Cópias antigas apagadas (tabela acima).
4. Docker Desktop no login (`AutoStart`) + guarda `pt.motta.wa-mcp-up` para o caso de o Dock ainda não ter montado. Auto-login/FileVault/TCC/energia intocados. Sem reinício do Mac para teste.
5. Alertas: notificações macOS + Donna (a cargo dela). Healthchecks.io não montado.

## Pendentes que restam
1. Cloudflare Access (camada extra à frente do túnel): opcional, não ativado.
2. Abertos de etapas anteriores (precisam do telemóvel/tempo): confirmar reprodução de uma nota de voz, verificar a transcrição automática ao vivo e o `get_updates` após 24 h.
3. Atualizar a toolchain Go da caixa para ≥ 1.27.4 (só afeta a máquina de desenvolvimento).
4. O login item oficial do Docker Desktop pode só ficar registado na próxima abertura da app; o LaunchAgent cobre o arranque entretanto. Não se ensaiou um arranque a frio (exigiria parar o Docker ou desmontar o Dock).
