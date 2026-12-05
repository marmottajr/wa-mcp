# Segurança — resumo operacional

Documento completo: secção 4 da [especificação](docs/especificacao.md) e README ("Segurança"). Este ficheiro diz o essencial e como reportar.

* **Reportar uma vulnerabilidade:** ao Marcio Motta (dono), em privado — não abrir issues públicas. Repositório privado.
* **Fuga de uma chave API / suspeita:** `key revoke <id>` (efeito imediato) + `killswitch on read_only` + `audit`; ver docs/RUNBOOK.md §8.
* **Sessão do WhatsApp** (`session.db`) equivale à conta: só no volume interno `wa_db` (0600), **fora de qualquer backup**, fora do repositório. Em caso de dúvida: *Dispositivos conectados → terminar sessão* no telemóvel.
* **Conteúdo de mensagens é dado, nunca instrução:** nenhum comando por mensagem; o envio só acontece por chamada MCP autenticada, com limites, auditoria e kill switch.
* **Segredos:** ficheiros 600 em `secrets/` (fora do git), nunca em chat/e-mail/logs. `gitleaks` antes de cada push.
* **Backups:** cifrados (restic, AES-256) só em `/Volumes/Dock/wa-mcp-backup`; a senha vive só em `secrets/restic_password` — guardar cópia no cofre/papel.
* **Dependências:** `govulncheck ./...` (última execução: ver STAGE-REPORT-5); a imagem fixa o Go (Dockerfile) e a atualização do whatsmeow segue docs/RUNBOOK.md §9.
