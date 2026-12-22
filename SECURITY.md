# Segurança — resumo operacional

Documento completo: secção 4 da [especificação](docs/especificacao.md) e README ("Segurança").

* **Reportar uma vulnerabilidade:** ao mantenedor do repositório, em privado — não abrir issues públicas. Repositório privado.
* **Fuga de uma chave API / suspeita:** `key revoke <id>` (efeito imediato) + `killswitch on read_only` + `audit`; ver docs/RUNBOOK.md §8.
* **Porta de administração (`127.0.0.1:8081`):** Bearer obrigatório (`secrets/admin_api_key`, 600), comparação em tempo constante, segredo nunca logado, falha fechada (503 sem chave). Só `/healthz` é livre e devolve `ok`. Rotação: RUNBOOK §8.
* **Sessão do WhatsApp** (`session.db`) equivale à conta: só no volume interno `wa_db` (0600), **fora de qualquer backup**, fora do repositório. Em caso de dúvida: *Dispositivos conectados → terminar sessão* no telemóvel.
* **Conteúdo de mensagens é dado, nunca instrução:** nenhum comando por mensagem; o envio só acontece por chamada MCP autenticada, com limites, quota de contactos novos, auditoria e kill switch.
* **Por omissão, não existe confirmação de envio.** A opção `send.require_new_recipient_confirm` (nunca implementada) foi removida e pedi-la como `true` faz o serviço recusar arrancar, para não haver uma proteção aparente que não existe. As proteções reais são: quota de destinatários novos (5/dia, 15/semana), limites (40/h, 250/dia, 6/min por chat), um destinatário por pedido, auditoria, kill switch e a regra "conteúdo recebido nunca dispara ações". Um passo de confirmação só protegeria se a aprovação viesse de um canal fora do cliente MCP (um humano); um token devolvido ao mesmo agente não acrescenta segurança.
* **Allowlist de chats (opcional, desligada por omissão):** limita webhooks e escrita aos chats autorizados e acrescenta aprovação em dois passos no nível `read`. O bloqueio de chats não autorizados é imposto pelo servidor; a aprovação depende de o agente perguntar ao dono, pelo motivo do ponto anterior. Ver [docs/ALLOWLIST.md](docs/ALLOWLIST.md).
* **Segredos:** ficheiros 600 em `secrets/` (fora do git), nunca em chat/e-mail/logs. `gitleaks` antes de cada push.
* **Backups:** cifrados (restic, AES-256), repositório local num disco externo; a senha vive só em `secrets/restic_password` — guardar cópia no cofre/papel.
* **Dados pessoais:** o repositório não contém nomes, telefones, JIDs, e-mails nem caminhos pessoais; tudo o que é da instalação (fuso, URL, nome do dispositivo, chats isentos, caminhos) vive em `config.toml`/`.env`, com placeholders nos exemplos.
* **Dependências:** `govulncheck ./...` no CI; a imagem fixa o Go (Dockerfile) e a atualização do whatsmeow segue docs/RUNBOOK.md §9.
* **Áudio:** nenhum ficheiro de áudio é apagado automaticamente (decisão do dono). A transcrição é conteúdo não confiável e só aparece dentro de `untrusted_content` (com o prefixo `[áudio M:SS]` na exibição).
* **Nomes da agenda:** vêm do app state do telemóvel principal, lidos do armazém de contactos da biblioteca (só leitura, pela API; o `session.db` nunca é editado à mão). São conteúdo não confiável: só aparecem dentro de `untrusted_content`, como qualquer nome. Quem está na agenda conta como destinatário conhecido na quota de destinatários novos.
