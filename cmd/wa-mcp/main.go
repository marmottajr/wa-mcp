// wa-mcp — serviço WhatsApp ↔ MCP. Subcomandos: run | migrate | status | healthcheck |
// key {create,rotate,revoke,list} | killswitch {on,off,status} | pairing-window <dur> |
// allowlist {add,set,remove,list} | pair-code <+E164> | profile-photo {set <file>,get} | reprocess [--out] | dump [--db] | selftest-url | selftest-upload | webhook test | version
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	"wa-mcp/internal/alert"

	waLog "go.mau.fi/whatsmeow/util/log"

	"wa-mcp/internal/auth"
	"wa-mcp/internal/config"
	"wa-mcp/internal/guard"
	"wa-mcp/internal/httpd"
	"wa-mcp/internal/ingest/raw"
	"wa-mcp/internal/killswitch"
	"wa-mcp/internal/logredact"
	"wa-mcp/internal/mcpserver"
	"wa-mcp/internal/ownphoto"
	"wa-mcp/internal/profilepic"
	"wa-mcp/internal/session"
	"wa-mcp/internal/signedurl"
	"wa-mcp/internal/state"
	"wa-mcp/internal/store/sqlite"
	wm "wa-mcp/internal/wa/whatsmeow"
)

var version = "dev"

func die(format string, a ...any) {
	fmt.Fprintln(os.Stderr, logredact.Redact(fmt.Sprintf("erro: "+format, a...)))
	os.Exit(1)
}

func main() {
	// Logs sempre mascarados (números/JIDs, ids de mensagem, texto/nomes), incluindo slog.Default().
	slog.SetDefault(slog.New(logredact.NewHandler(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))))
	cfgPath := os.Getenv("WA_MCP_CONFIG")
	if cfgPath == "" {
		cfgPath = "/etc/wa-mcp/config.toml"
	}
	if len(os.Args) < 2 {
		die("uso: wa-mcp <run|migrate|status|connlog|transcribe-queue|transcribe-backlog|contacts-stats|healthcheck|key|allowlist|killswitch|pairing-window|pair-code|profile-photo|reprocess|dump|selftest-url|selftest-upload|webhook|version>")
	}
	cmd, args := os.Args[1], os.Args[2:]
	if cmd == "version" {
		fmt.Println(version)
		return
	}
	if cmd == "healthcheck" {
		healthcheck()
		return
	}
	if cmd == "run" { // a guarda do disco de dados vem antes de qualquer outra coisa
		if err := guard.FromEnv().Check(); err != nil {
			fmt.Fprintln(os.Stderr, "wa-mcp: a recusar arrancar:", err)
			os.Exit(78)
		}
	}
	cfg, err := config.Load(cfgPath)
	if err != nil {
		die("%v", err)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	switch cmd {
	case "run":
		run(ctx, cfg, args)
	case "migrate":
		db := openArchive(ctx, cfg)
		v, _ := sqlite.Migrate(ctx, db)
		fmt.Println("schema_version", v)
	case "status":
		cmdStatus(ctx, cfg)
	case "key":
		cmdKey(ctx, cfg, args)
	case "killswitch":
		cmdKill(ctx, cfg, args)
	case "chat":
		cmdChat(ctx, cfg, args)
	case "allowlist":
		cmdAllowlist(ctx, cfg, args)
	case "audit":
		cmdAudit(ctx, cfg, args)
	case "connlog":
		cmdConnLog(ctx, cfg, args)
	case "transcribe-queue":
		cmdTranscribeQueue(ctx, cfg)
	case "heal-stats":
		cmdHealStats(ctx, cfg)
	case "rawdecode":
		cmdRawDecode(ctx, cfg, args)
	case "rawstats":
		cmdRawStats(ctx, cfg, args)
	case "contacts-stats":
		cmdContactsStats(ctx, cfg)
	case "transcribe-backlog":
		cmdTranscribeBacklog(ctx, cfg, args)
	case "snapshot":
		cmdSnapshot(ctx, cfg, args)
	case "restore":
		cmdRestore(ctx, cfg, args)
	case "verify-restore":
		cmdVerifyRestore(ctx, cfg, args)
	case "backup-report":
		cmdBackupReport(ctx, cfg, args)
	case "alerts":
		cmdAlerts(ctx, cfg, args)
	case "pairing-window":
		cmdPairWindow(cfg, args)
	case "pair-code":
		if len(args) != 1 || !strings.HasPrefix(args[0], "+") {
			die("uso: wa-mcp pair-code +<cc><número> (exige pairing-window aberta)")
		}
		writeControl(cfg, "PAIR_PHONE", args[0])
		fmt.Println("pedido registado; o código aparece em", filepath.Join(cfg.Paths.PairDir, "code.txt"))
	case "profile-photo":
		if err := runProfilePhoto(ctx, cfg, os.Stdout, args); err != nil {
			die("%v", err)
		}
	case "reprocess":
		cmdReprocess(ctx, cfg, args)
	case "dump":
		cmdDump(ctx, cfg, args)
	case "inspect-history":
		cmdInspectHistory(ctx, cfg, args)
	case "selftest-url":
		cmdSelftestURL(ctx, cfg, args)
	case "selftest-upload":
		cmdSelftestUpload(ctx, cfg, args)
	case "webhook":
		cmdWebhook(ctx, cfg, args)
	default:
		die("subcomando desconhecido %q", cmd)
	}
}

func openArchive(ctx context.Context, cfg *config.Config) *sql.DB {
	if err := os.MkdirAll(cfg.Paths.DBDir, 0o700); err != nil {
		die("%v", err)
	}
	db, err := sqlite.OpenArchive(filepath.Join(cfg.Paths.DBDir, "archive.db"))
	if err != nil {
		die("%v", err)
	}
	if _, err := sqlite.Migrate(ctx, db); err != nil {
		die("migração: %v", err)
	}
	return db
}

func keyStore(cfg *config.Config, db *sql.DB) *auth.Store {
	pepper, err := cfg.ReadSecret("api_key_pepper")
	if err != nil {
		die("%v", err)
	}
	return &auth.Store{DB: db, Pepper: pepper}
}

func signer(cfg *config.Config) *signedurl.Signer {
	k, err := cfg.ReadSecret("url_signing_key")
	if err != nil {
		die("%v", err)
	}
	return &signedurl.Signer{Key: k}
}

func run(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	stub := fs.Bool("stub", false, "Etapa 0: sem WhatsApp (estado fictício)")
	fs.Parse(args)
	log := slog.New(logredact.NewHandler(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo})))
	loc, err := cfg.Location() // validado em config.Load
	if err != nil {
		loc = time.UTC
	}
	gd := guard.FromEnv()
	if err := gd.Check(); err != nil {
		fmt.Fprintln(os.Stderr, "wa-mcp: a recusar arrancar:", err)
		os.Exit(78)
	}
	if gd.Enabled() {
		go func() { // disco desmontado em funcionamento: falhar fechado (o Docker não rearranca sem o disco)
			for range time.Tick(15 * time.Second) {
				if err := gd.Check(); err != nil {
					log.Error("disco de dados desapareceu; a terminar", "err", err)
					os.Exit(78)
				}
			}
		}()
	}
	db := openArchive(ctx, cfg)
	defer db.Close()
	lock, err := session.AcquireLock(filepath.Join(cfg.Paths.DBDir, "wa-mcp.lock"))
	if err != nil {
		die("%v", err)
	}
	defer lock.Release()
	for _, d := range []string{cfg.Paths.MediaDir, cfg.Paths.RawDir, cfg.Paths.UploadsDir, cfg.Paths.PairDir, controlDir(cfg)} {
		_ = os.MkdirAll(d, 0o750)
	}
	ks := &killswitch.KS{DB: db, SentinelPath: filepath.Join(controlDir(cfg), "KILL")}
	st := state.New(cfg.WA.DeviceName)
	deps := &mcpserver.Deps{DB: db, State: st, KS: ks, Log: log, SendEnabled: cfg.Send.Enabled, Loc: loc, WarnExpiryDays: cfg.Auth.WarnBeforeExpiryDays}
	// Etapa 5: alertas persistentes + monitor de saúde
	hub := &alert.Hub{DB: db, Log: log, File: filepath.Join(controlDir(cfg), "alerts.jsonl")}
	alert.SetDefault(hub)
	deps.Alerts, deps.MediaDir, deps.DBDir = hub, cfg.Paths.MediaDir, cfg.Paths.DBDir
	deps.BackupMaxAgeH = envInt("WA_MCP_BACKUP_MAX_AGE_H", 30, 2, 24*30)

	var sup *session.Supervisor
	if *stub {
		st.SetState("stub")
		deps.Allow = newAllowlist(cfg, db, nil)
		deps.WAVersion = "n/a (stub)"
	} else {
		sdb, err := sqlite.OpenSession(filepath.Join(cfg.Paths.DBDir, "session.db"))
		if err != nil {
			die("%v", err)
		}
		_ = os.Chmod(filepath.Join(cfg.Paths.DBDir, "session.db"), 0o600)
		ad, err := wm.New(ctx, sdb, wm.Options{DeviceName: cfg.WA.DeviceName, PlatformType: cfg.WA.PlatformType, RequireFullSync: cfg.WA.RequireFullSync, Log: waLogger()})
		if err != nil {
			die("whatsmeow: %v", err)
		}
		defer ad.Close()
		deps.WAVersion = ad.Version()
		deps.Allow = newAllowlist(cfg, db, ad.OwnJIDs)
		rs, err := raw.New(db, cfg.Paths.RawDir, cfg.Archive.Newsletters)
		if err != nil {
			die("%v", err)
		}
		sup = &session.Supervisor{Adapter: ad, DB: db, Raw: rs, KS: ks, State: st, Log: log, ControlDir: controlDir(cfg), PairDir: cfg.Paths.PairDir,
			KeepAliveMaxFail: time.Duration(cfg.Session.KeepAliveMaxFailS) * time.Second,
			SilenceReconnect: time.Duration(cfg.Session.SilenceReconnectMin) * time.Minute}
		startStage2(ctx, cfg, db, ad, rs, sup, st, deps, log)
		startSend(ctx, cfg, db, ad, rs, sup, ks, deps, sup.OnSaved, log)
		// get_profile_picture (escopo read): só leitura no WhatsApp; download com guardas SSRF; cache 5 min; limite por hora
		deps.ProfilePic = &profilepic.Service{Client: ad, Fetcher: profilepic.NewFetcher(), InlineMax: cfg.MCP.InlineMaxBytes,
			PerHour: envInt("WA_MCP_PROFILE_PIC_PER_HOUR", profilepic.DefaultPerHour, 1, 3600), Log: log}
		// own profile photo: requests from the local CLI (control directory); the MCP tools use send.ProfileService
		go (&ownphoto.Service{Client: ad, KS: ks, ControlDir: controlDir(cfg), UploadsDir: cfg.Paths.UploadsDir, Log: log}).Run(ctx)
	}
	if deps.Allow.On() {
		sum := deps.Allow.Summary(ctx)
		log.Info("chat allowlist enabled (fail-closed)", "entries", sum.Count, "read", sum.Read, "auto", sum.Auto, "approval_ttl_h", cfg.Allowlist.ApprovalTTLHours)
	}
	mcpserver.AppVersion = version
	startHealth(ctx, cfg, hub, st, ks, deps, log)
	pub := &httpd.Public{DB: db, Keys: keyStore(cfg, db), Fails: auth.NewFailLimiter(cfg.Auth.MaxFailedPerIP10Min), Signer: signer(cfg),
		MCP: mcpserver.New(deps), Log: log, MediaDir: cfg.Paths.MediaDir, UploadsDir: cfg.Paths.UploadsDir,
		ProxyHdr: cfg.Server.TrustedProxyHdr, RequireProxy: cfg.Server.RequireProxy, AllowedHosts: cfg.Server.AllowedHosts, MaxMCPBody: 4 << 20}
	srv := &http.Server{Addr: cfg.Server.Listen, Handler: pub.Handler(), ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10, IdleTimeout: 120 * time.Second}
	adminKey, kerr := cfg.ReadSecret(cfg.Server.AdminKeyFile)
	if kerr != nil {
		// falha fechada: a porta de administração só serve /healthz (o resto responde 503)
		log.Error("administração DESATIVADA: chave de administração indisponível (só /healthz responde)", "err", kerr)
		adminKey = nil
	}
	adm := &http.Server{Addr: cfg.Server.AdminListen, Handler: (&httpd.Admin{PairDir: cfg.Paths.PairDir, Key: adminKey, Status: func(r *http.Request) any { return mcpserver.AdminStatus(r.Context(), deps) }}).Handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			die("listen: %v", err)
		}
	}()
	go func() {
		if err := adm.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			die("admin: %v", err)
		}
	}()
	log.Info("wa-mcp a correr", "version", version, "listen", cfg.Server.Listen, "admin", cfg.Server.AdminListen, "stub", *stub)
	if sup != nil {
		go func() {
			if err := sup.Run(ctx); err != nil && !errors.Is(err, context.Canceled) {
				log.Error("supervisor", "err", err)
			}
		}()
	}
	<-ctx.Done()
	sctx, c := context.WithTimeout(context.Background(), 10*time.Second)
	defer c()
	_ = srv.Shutdown(sctx)
	_ = adm.Shutdown(sctx)
}

// waLogger: logs da biblioteca (WARN por defeito; WA_MCP_WA_LOG=INFO|DEBUG para diagnóstico).
// Nunca usar DEBUG de forma permanente: pode incluir metadados de stanzas.
func waLogger() waLog.Logger {
	lvl := os.Getenv("WA_MCP_WA_LOG")
	if lvl == "" {
		lvl = "WARN"
	}
	return wm.RedactingLogger(waLog.Stdout("wa", lvl, false)) // mascara números e texto entre aspas
}

func controlDir(cfg *config.Config) string {
	return filepath.Join(filepath.Dir(cfg.Paths.PairDir), "control")
}

func writeControl(cfg *config.Config, name, val string) {
	d := controlDir(cfg)
	_ = os.MkdirAll(d, 0o750)
	if err := os.WriteFile(filepath.Join(d, name), []byte(val+"\n"), 0o640); err != nil {
		die("%v", err)
	}
}

func cmdPairWindow(cfg *config.Config, args []string) {
	d := 15 * time.Minute
	if len(args) > 0 {
		var err error
		if d, err = time.ParseDuration(args[0]); err != nil || d <= 0 || d > time.Hour {
			die("duração inválida (máx. 1h)")
		}
	}
	until := time.Now().Add(d)
	writeControl(cfg, "PAIR_UNTIL", strconv.FormatInt(until.Unix(), 10))
	fmt.Println("janela de emparelhamento aberta até", until.Format(time.RFC3339), "— QR em", filepath.Join(cfg.Paths.PairDir, "qr.png"))
}

func healthcheck() {
	if err := guard.FromEnv().Check(); err != nil {
		os.Exit(1)
	}
	c := &http.Client{Timeout: 3 * time.Second}
	r, err := c.Get("http://127.0.0.1:8081/healthz")
	if err != nil || r.StatusCode != 200 {
		os.Exit(1)
	}
}

func cmdStatus(ctx context.Context, cfg *config.Config) {
	c := &http.Client{Timeout: 3 * time.Second}
	key, kerr := cfg.ReadSecret(cfg.Server.AdminKeyFile)
	if kerr != nil {
		die("chave de administração indisponível: %v", kerr)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1"+cfg.Server.AdminListen+"/status", nil)
	req.Header.Set("Authorization", "Bearer "+string(key))
	r, err := c.Do(req)
	if err != nil {
		die("serviço não responde: %v", err)
	}
	defer r.Body.Close()
	if r.StatusCode != http.StatusOK {
		die("administração respondeu HTTP %d", r.StatusCode)
	}
	var v any
	json.NewDecoder(r.Body).Decode(&v)
	b, _ := json.MarshalIndent(v, "", "  ")
	fmt.Println(string(b))
}

func cmdKey(ctx context.Context, cfg *config.Config, args []string) {
	if len(args) < 1 {
		die("uso: key create|rotate|revoke|list|scopes")
	}
	db := openArchive(ctx, cfg)
	ks := keyStore(cfg, db)
	switch args[0] {
	case "create":
		fs := flag.NewFlagSet("create", flag.ExitOnError)
		name := fs.String("name", "", "nome (ex.: agent-prod)")
		scopes := fs.String("scopes", "read media send admin_read", "escopos")
		exp := fs.Int("expiry-days", cfg.Auth.KeyDefaultExpiryDays, "dias até expirar (0 = sem)")
		fs.Parse(args[1:])
		if *name == "" {
			die("--name obrigatório")
		}
		tok, k, err := ks.Create(ctx, *name, []string{*scopes}, *exp)
		if err != nil {
			die("%v", err)
		}
		fmt.Fprintf(os.Stderr, "chave criada: key_id=%s name=%s scopes=%q (o segredo vai só para stdout, uma única vez)\n", k.KeyID, k.Name, strings.Join(k.Scopes, " "))
		fmt.Println(tok)
	case "rotate":
		if len(args) < 2 {
			die("uso: key rotate <key_id>")
		}
		tok, k, err := ks.Rotate(ctx, args[1], time.Duration(cfg.Auth.RotateOverlapDays)*24*time.Hour, cfg.Auth.KeyDefaultExpiryDays)
		if err != nil {
			die("%v", err)
		}
		fmt.Fprintf(os.Stderr, "nova chave %s; a antiga %s expira em %d dias\n", k.KeyID, args[1], cfg.Auth.RotateOverlapDays)
		fmt.Println(tok)
	case "revoke":
		if len(args) < 2 {
			die("uso: key revoke <key_id> [motivo]")
		}
		reason := "cli"
		if len(args) > 2 {
			reason = strings.Join(args[2:], " ")
		}
		if err := ks.Revoke(ctx, args[1], reason); err != nil {
			die("%v", err)
		}
		fmt.Println("revogada", args[1])
	case "scopes":
		// key scopes <key_id> add|remove|set <escopos…> — efeito imediato, sem trocar o token
		// (ex.: dar a gestão de grupos a uma chave existente: key scopes k_xxxxxxxx add groups)
		if len(args) < 4 {
			die("uso: key scopes <key_id> add|remove|set <escopo> [escopo…]   (escopos: read media send admin_read groups profile)")
		}
		k, err := ks.Get(ctx, args[1])
		if err != nil {
			die("chave %s: %v", args[1], err)
		}
		var given []string
		for _, a := range args[3:] {
			given = append(given, strings.Fields(strings.ReplaceAll(a, ",", " "))...)
		}
		next := []string{}
		switch args[2] {
		case "set":
			next = given
		case "add":
			next = append(next, k.Scopes...)
			next = append(next, given...)
		case "remove":
			drop := map[string]bool{}
			for _, g := range given {
				drop[g] = true
			}
			for _, sc := range k.Scopes {
				if !drop[sc] {
					next = append(next, sc)
				}
			}
		default:
			die("uso: key scopes <key_id> add|remove|set <escopo> [escopo…]")
		}
		nk, err := ks.SetScopes(ctx, args[1], next)
		if err != nil {
			die("%v", err)
		}
		fmt.Printf("key_id=%s scopes=%q (efeito imediato; o token não muda)\n", nk.KeyID, strings.Join(nk.Scopes, " "))
	case "list":
		keys, err := ks.List(ctx)
		if err != nil {
			die("%v", err)
		}
		tw := tabwriter.NewWriter(os.Stdout, 2, 2, 2, ' ', 0)
		fmt.Fprintln(tw, "KEY_ID\tNAME\tSCOPES\tEXPIRES\tREVOKED\tLAST_USED\tREPLACED_BY")
		f := func(n sql.NullInt64) string {
			if !n.Valid {
				return "-"
			}
			return time.UnixMilli(n.Int64).Format("2006-01-02 15:04")
		}
		for _, k := range keys {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", k.KeyID, k.Name, strings.Join(k.Scopes, ","), f(k.ExpiresTS), f(k.RevokedTS), f(k.LastUsedTS), k.ReplacedBy.String)
		}
		tw.Flush()
	default:
		die("subcomando key desconhecido")
	}
}

func cmdKill(ctx context.Context, cfg *config.Config, args []string) {
	db := openArchive(ctx, cfg)
	ks := &killswitch.KS{DB: db, SentinelPath: filepath.Join(controlDir(cfg), "KILL")}
	if len(args) == 0 {
		args = []string{"status"}
	}
	switch args[0] {
	case "on":
		mode := "read_only"
		if len(args) > 1 {
			mode = args[1]
		}
		s, err := ks.Engage(ctx, mode, "cli", "cli")
		if err != nil {
			die("%v", err)
		}
		fmt.Println(s.State)
	case "off":
		if err := ks.Off(ctx); err != nil {
			die("%v", err)
		}
		fmt.Println("off")
	default:
		s, _ := ks.Get(ctx)
		b, _ := json.Marshal(s)
		fmt.Println(string(b))
	}
}

// cmdChat: lista de exclusão do MCP (chats.mcp_denied) — efeito imediato, sem reiniciar.
// Uso: wa-mcp chat deny <jid> | allow <jid> | denied
func cmdChat(ctx context.Context, cfg *config.Config, args []string) {
	db := openArchive(ctx, cfg)
	defer db.Close()
	if len(args) == 0 {
		args = []string{"denied"}
	}
	switch args[0] {
	case "deny", "allow":
		if len(args) != 2 {
			die("uso: wa-mcp chat %s <jid>", args[0])
		}
		v := 0
		if args[0] == "deny" {
			v = 1
		}
		r, err := db.ExecContext(ctx, `UPDATE chats SET mcp_denied=? WHERE jid=?`, v, args[1])
		if err != nil {
			die("%v", err)
		}
		if n, _ := r.RowsAffected(); n == 0 {
			die("chat %s não existe no arquivo", args[1])
		}
		fmt.Printf("%s: mcp_denied=%d\n", args[1], v)
	case "denied":
		rows, err := db.QueryContext(ctx, `SELECT jid, type FROM chats WHERE mcp_denied=1 ORDER BY jid`)
		if err != nil {
			die("%v", err)
		}
		defer rows.Close()
		n := 0
		for rows.Next() {
			var j, t string
			rows.Scan(&j, &t)
			fmt.Println(j, t)
			n++
		}
		fmt.Printf("%d chat(s) na lista de exclusão\n", n)
	default:
		die("uso: wa-mcp chat deny <jid> | allow <jid> | denied")
	}
}

// selftest-url: cria um ficheiro de teste no CAS e imprime uma URL assinada (Etapa 0, critério 4).
func cmdSelftestURL(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("selftest-url", flag.ExitOnError)
	keyID := fs.String("key-id", "", "key_id (público) a que a URL fica ligada")
	ttl := fs.Duration("ttl", 60*time.Second, "validade")
	single := fs.Bool("single-use", false, "uso único")
	fs.Parse(args)
	if *keyID == "" {
		die("--key-id obrigatório")
	}
	content := []byte(strings.Repeat("wa-mcp selftest 0123456789\n", 4096)) // ~110 KiB
	sum := sha256.Sum256(content)
	sha := hex.EncodeToString(sum[:])
	p := filepath.Join(cfg.Paths.MediaDir, sha[:2], sha[2:4], sha+".txt")
	_ = os.MkdirAll(filepath.Dir(p), 0o750)
	if _, err := os.Stat(p); err != nil {
		if err := os.WriteFile(p, content, 0o440); err != nil {
			die("%v", err)
		}
	}
	tok, exp, err := signer(cfg).Sign(signedurl.Claims{Kind: "m", KeyID: *keyID, Ref: sha, SingleUse: *single}, *ttl)
	if err != nil {
		die("%v", err)
	}
	fmt.Printf("%s/m/%s\nsha256=%s size=%d expires=%s\n", strings.TrimRight(cfg.Server.PublicBaseURL, "/"), tok, sha, len(content), exp.Format(time.RFC3339))
}

func cmdSelftestUpload(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("selftest-upload", flag.ExitOnError)
	keyID := fs.String("key-id", "", "key_id")
	size := fs.Int64("size", 1024, "bytes esperados")
	mimeT := fs.String("mime", "application/pdf", "content-type esperado")
	fs.Parse(args)
	if *keyID == "" {
		die("--key-id obrigatório")
	}
	db := openArchive(ctx, cfg)
	b := make([]byte, 8)
	rand.Read(b)
	id := "up_" + hex.EncodeToString(b)
	now := time.Now()
	_, err := db.ExecContext(ctx, `INSERT INTO uploads(upload_id,key_id,file_name,mime,expected_size,state,created_ts,expires_ts) VALUES(?,?,?,?,?,'reserved',?,?)`,
		id, *keyID, "selftest.bin", *mimeT, *size, now.UnixMilli(), now.Add(15*time.Minute).UnixMilli())
	if err != nil {
		die("%v", err)
	}
	tok, exp, _ := signer(cfg).Sign(signedurl.Claims{Kind: "u", KeyID: *keyID, Ref: id, MaxBytes: *size, MIME: *mimeT}, 15*time.Minute)
	fmt.Printf("%s/u/%s?t=%s\nexpires=%s\n", strings.TrimRight(cfg.Server.PublicBaseURL, "/"), id, tok, exp.Format(time.RFC3339))
}

// cmdAudit: últimas tentativas de envio (send_audit). Por defeito sem pré-visualização do conteúdo.
// Uso: wa-mcp audit [--n 20] [--preview]
func cmdAudit(ctx context.Context, cfg *config.Config, args []string) {
	fs := flag.NewFlagSet("audit", flag.ExitOnError)
	n := fs.Int("n", 20, "linhas")
	prev := fs.Bool("preview", false, "mostrar a pré-visualização (≤ 80 car.)")
	fs.Parse(args)
	db := openArchive(ctx, cfg)
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT id, ts, key_id, tool, to_jid, recipient_kind, content_kind, outcome, COALESCE(block_reason,''), COALESCE(limit_exempt,''), COALESCE(latency_ms,0), COALESCE(content_preview,''), COALESCE(auth_mode,'-'), COALESCE(approval_id,'-')
		FROM send_audit ORDER BY id DESC LIMIT ?`, *n)
	if err != nil {
		die("%v", err)
	}
	defer rows.Close()
	tw := tabwriter.NewWriter(os.Stdout, 2, 2, 2, ' ', 0)
	head := "ID\tTS\tKEY\tTOOL\tTO\tKIND\tCONTENT\tOUTCOME\tREASON\tEXEMPT\tMS\tPREVIEW"
	if cfg.Allowlist.Enabled {
		head += "\tAUTH\tAPPROVAL"
	}
	fmt.Fprintln(tw, head)
	for rows.Next() {
		var id, ts, lat int64
		var key, tool, to, rk, ck, out, reason, ex, pv, auth, approval string
		_ = rows.Scan(&id, &ts, &key, &tool, &to, &rk, &ck, &out, &reason, &ex, &lat, &pv, &auth, &approval)
		if !*prev {
			pv = fmt.Sprintf("<%d car.>", len([]rune(pv)))
		}
		if len(to) > 8 { // nunca o número completo no terminal/logs
			to = "…" + to[len(to)-8:]
		}
		if cfg.Allowlist.Enabled {
			pv += "\t" + auth + "\t" + approval
		}
		fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%d\t%s\n", id, time.UnixMilli(ts).Format("2006-01-02 15:04:05"), key, tool, to, rk, ck, out, reason, ex, lat, pv)
	}
	tw.Flush()
}
