package transcribe

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"wa-mcp/internal/store/sqlite"
)

// Fake test key: must never appear in logs, errors, last_error or Stats.
const testKey = "TEST-GEMINI-KEY-0123456789abcdef"

type gemEnv struct {
	db        *sql.DB
	w         *Worker
	g         *Gemini
	logs      *bytes.Buffer
	sha       string
	whisperN  atomic.Int64
	geminiN   atomic.Int64
	whisperOK atomic.Bool
	gemini    atomic.Pointer[http.HandlerFunc] // behaviour of the fake Gemini server (setGemini)
	lastReq   atomic.Pointer[http.Request]
	lastBody  atomic.Pointer[[]byte]
}

// newGemEnv: archive with 1 audio message (duration dur s; <0 = unknown), fake whisper and Gemini.
func newGemEnv(t *testing.T, dur int) *gemEnv {
	t.Helper()
	dir := t.TempDir()
	db, err := sqlite.OpenArchive(filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := sqlite.Migrate(context.Background(), db); err != nil {
		t.Fatal(err)
	}
	e := &gemEnv{db: db, logs: &bytes.Buffer{}, sha: strings.Repeat("cd", 32)}
	e.whisperOK.Store(true)
	mediaDir := filepath.Join(dir, "media")
	_ = os.MkdirAll(filepath.Join(mediaDir, "cd", "cd"), 0o755)
	_ = os.WriteFile(filepath.Join(mediaDir, "cd", "cd", e.sha+".ogg"), []byte("OggS-fake-audio"), 0o644)
	durSQL := "NULL"
	if dur >= 0 {
		durSQL = fmt.Sprint(dur)
	}
	for _, q := range []string{
		`INSERT INTO jids (jid, kind, first_seen_ts, last_seen_ts) VALUES ('1555911111111@s.whatsapp.net','pn',0,0)`,
		`INSERT INTO chats (id, jid, type, updated_ts) VALUES (1,'1555911111111@s.whatsapp.net','dm',0)`,
		`INSERT INTO messages (id, chat_id, wa_message_id, sender_jid, from_me, ts, type, source, created_ts, updated_ts) VALUES (1,1,'A1','1555911111111@s.whatsapp.net',0,0,'ptt','live',0,0)`,
		`INSERT INTO media_files (sha256, size_bytes, rel_path, stored_ts) VALUES ('` + e.sha + `', 15, 'media/cd/cd/` + e.sha + `.ogg', 0)`,
		`INSERT INTO message_media (message_id, kind, media_sha256, download_state, duration_s) VALUES (1,'ptt','` + e.sha + `','done',` + durSQL + `)`,
		`INSERT INTO transcription_jobs (message_id, media_sha256, state, next_attempt_ts, created_ts, updated_ts) VALUES (1,'` + e.sha + `','queued',0,0,0)`,
		`INSERT INTO webhook_outbox (event_type, message_id, chat_jid, wa_message_id, payload_json, next_attempt_ts, created_ts) VALUES ('message_new',1,'1555911111111@s.whatsapp.net','A1','{}',0,0)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
	whisper := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.whisperN.Add(1)
		if !e.whisperOK.Load() {
			w.WriteHeader(500)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"text": " olá do whisper Zentrix "})
	}))
	t.Cleanup(whisper.Close)
	gem := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		e.geminiN.Add(1)
		b, _ := io.ReadAll(r.Body)
		e.lastReq.Store(r)
		e.lastBody.Store(&b)
		(*e.gemini.Load())(w, r)
	}))
	t.Cleanup(gem.Close)
	e.setGemini(okGemini("olá do gemini Acme"))
	e.g = &Gemini{APIKey: testKey, BaseURL: gem.URL + "/v1beta", LanguageCodes: []string{"pt-BR"},
		Vocabulary: []string{"Acme", "Zentrix", "Foobar"}, Diarization: true, Timeout: 5 * time.Second}
	e.w = &Worker{DB: db, MediaDir: mediaDir, URL: whisper.URL, Model: "ggml-small-q5_1", Language: "pt", Webhook: true,
		Primary: e.g, Log: slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	return e
}

func (e *gemEnv) setGemini(h http.HandlerFunc) { e.gemini.Store(&h) }

func okGemini(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"steps": []any{map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}}})
	}
}

func (e *gemEnv) run(t *testing.T) {
	t.Helper()
	if ok, err := e.w.RunOne(context.Background()); !ok || err != nil {
		t.Fatal(ok, err)
	}
}

type stored struct{ engine, model, language, text, jobState, jobModel, jobLang string }

func (e *gemEnv) stored(t *testing.T) stored {
	t.Helper()
	var s stored
	var m, l, jm, jl sql.NullString
	_ = e.db.QueryRow(`SELECT engine, model, language, text FROM media_text WHERE media_sha256=?`, e.sha).Scan(&s.engine, &m, &l, &s.text)
	_ = e.db.QueryRow(`SELECT state, model, language FROM transcription_jobs WHERE message_id=1`).Scan(&s.jobState, &jm, &jl)
	s.model, s.language, s.jobModel, s.jobLang = m.String, l.String, jm.String, jl.String
	return s
}

func (e *gemEnv) reqJSON(t *testing.T) map[string]any {
	t.Helper()
	p := e.lastBody.Load()
	if p == nil {
		t.Fatal("Gemini received no request")
	}
	var m map[string]any
	if err := json.Unmarshal(*p, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func tcfg(m map[string]any) map[string]any {
	return m["generation_config"].(map[string]any)["transcription_config"].(map[string]any)
}

func TestGeminiRequestPayloadAndHeaders(t *testing.T) {
	e := newGemEnv(t, 60)
	e.run(t)
	r := e.lastReq.Load()
	if r.Method != http.MethodPost || r.URL.Path != "/v1beta/interactions" {
		t.Fatalf("%s %s", r.Method, r.URL.Path)
	}
	if r.Header.Get("x-goog-api-key") != testKey || r.Header.Get("Content-Type") != "application/json" {
		t.Fatal("wrong headers")
	}
	if strings.Contains(r.URL.String(), testKey) || r.URL.RawQuery != "" || r.Header.Get("Authorization") != "" {
		t.Fatal("the key must not go in the URL")
	}
	m := e.reqJSON(t)
	if m["model"] != "gemini-transcribe-1" {
		t.Fatal(m["model"])
	}
	in := m["input"].([]any)[0].(map[string]any)
	if in["type"] != "audio" || in["mime_type"] != "audio/ogg" || in["data"] != "T2dnUy1mYWtlLWF1ZGlv" { // base64("OggS-fake-audio")
		t.Fatalf("input %v", in)
	}
	tc := tcfg(m)
	mode := tc["mode"].(map[string]any)
	if mode["type"] != "verbatim" || mode["diarization_mode"] != "speaker" {
		t.Fatalf("mode %v", mode)
	}
	if fmt.Sprint(tc["language_codes"]) != "[pt-BR]" || fmt.Sprint(tc["custom_vocabulary"]) != "[Acme Zentrix Foobar]" {
		t.Fatalf("%v", tc)
	}
	if strings.Contains(string(*e.lastBody.Load()), "smart") {
		t.Fatal("smart mode must never be used")
	}
}

func TestGeminiOmitsEmptyVocabularyAndLanguages(t *testing.T) {
	e := newGemEnv(t, 60)
	e.g.Vocabulary, e.g.LanguageCodes = nil, nil
	e.run(t)
	tc := tcfg(e.reqJSON(t))
	if _, ok := tc["custom_vocabulary"]; ok {
		t.Fatal("empty custom_vocabulary should be omitted")
	}
	if _, ok := tc["language_codes"]; ok {
		t.Fatal("empty language_codes should be omitted (automatic detection)")
	}
	if tc["mode"].(map[string]any)["type"] != "verbatim" {
		t.Fatal("mode")
	}
	if s := e.stored(t); s.engine != EngineGemini || s.language != "" || s.jobLang != "" {
		t.Fatalf("%+v", s)
	}
}

func TestGeminiDiarizationByDuration(t *testing.T) {
	g := &Gemini{Diarization: true}
	for _, c := range []struct {
		dur  sql.NullInt64
		want bool
	}{
		{sql.NullInt64{Int64: 30, Valid: true}, true},
		{sql.NullInt64{Int64: 900, Valid: true}, true},
		{sql.NullInt64{Int64: 901, Valid: true}, false},
		{sql.NullInt64{}, false},
	} {
		b, err := g.buildRequest([]byte("x"), "audio/ogg", c.dur)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mode := tcfg(m)["mode"].(map[string]any)
		_, has := mode["diarization_mode"]
		if has != c.want || mode["type"] != "verbatim" {
			t.Fatalf("dur %v: %v", c.dur, mode)
		}
	}
	g.Diarization = false
	b, _ := g.buildRequest([]byte("x"), "audio/ogg", sql.NullInt64{Int64: 30, Valid: true})
	if !bytes.Contains(b, []byte(`"mode":{"type":"verbatim"}`)) {
		t.Fatalf("without diarization: %s", b)
	}
}

func TestGeminiDiarizationEndToEnd(t *testing.T) {
	for _, c := range []struct {
		dur  int
		want bool
	}{{600, true}, {1200, false}, {-1, false}} {
		e := newGemEnv(t, c.dur)
		e.w.MaxSeconds = 1800
		e.run(t)
		_, has := tcfg(e.reqJSON(t))["mode"].(map[string]any)["diarization_mode"]
		if has != c.want {
			t.Fatalf("dur %d: diarization %v", c.dur, has)
		}
	}
}

func TestMimeFor(t *testing.T) {
	for in, want := range map[string]string{"a.ogg": "audio/ogg", "a.OPUS": "audio/ogg", "a.mp3": "audio/mpeg", "a.m4a": "audio/m4a",
		"a.wav": "audio/wav", "a.aac": "audio/aac", "a.webm": "audio/webm", "a.flac": "audio/flac", "a.bin": "audio/ogg", "a": "audio/ogg"} {
		if got := mimeFor(in); got != want {
			t.Fatalf("%s: %s", in, got)
		}
	}
}

func TestParseGemini(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"output_text", `{"output_text":" tudo bem ","steps":[{"content":[{"text":"ignorado"}]}],"extra":{"x":1}}`, "tudo bem"},
		{"steps", `{"id":"i1","steps":[{"type":"model_output","content":[{"type":"text","text":"olá mundo"}]}]}`, "olá mundo"},
		{"one speaker", `{"steps":[{"content":[{"type":"text","text":"olá, tudo bem?","annotations":[
			{"type":"word_info","text":"olá,","speaker":"spk_1"},{"type":"word_info","text":"tudo bem?","speaker":"spk_1"}]}]}]}`, "olá, tudo bem?"},
		{"two speakers", `{"steps":[{"content":[{"type":"text","text":"Oi. Tudo bem? Sim. E você? Ótimo.","annotations":[
			{"type":"word_info","text":"Oi.","speaker":"spk_2","start_offset":"0s"},
			{"type":"word_info","text":"Tudo bem?","speaker":"spk_2"},
			{"type":"word_info","text":"Sim.","speaker":"spk_1"},
			{"type":"word_info","text":"E você?","speaker":"spk_1"},
			{"type":"word_info","text":"Ótimo.","speaker":"spk_2"},
			{"type":"other","text":"ignorar"}]}]}]}`, "Falante 1: Oi. Tudo bem?\nFalante 2: Sim. E você?\nFalante 1: Ótimo."},
		{"missing fields", `{"steps":[{},{"content":[{}]},{"content":[{"text":"fim"}]}]}`, "fim"},
	}
	for _, c := range cases {
		got, err := parseGemini([]byte(c.body))
		if err != nil || got != c.want {
			t.Fatalf("%s: %q %v", c.name, got, err)
		}
	}
	for _, bad := range []string{`not json`, `{}`, `{"output_text":"  ","steps":[{"content":[{"text":" "}]}]}`} {
		if _, err := parseGemini([]byte(bad)); err == nil {
			t.Fatalf("should have failed: %s", bad)
		}
	}
}

func TestGeminiStoresEngineModelAndIndexes(t *testing.T) {
	e := newGemEnv(t, 60)
	e.run(t)
	s := e.stored(t)
	if s.engine != "gemini" || s.model != "gemini-transcribe-1" || s.language != "pt-BR" || s.text != "olá do gemini Acme" {
		t.Fatalf("%+v", s)
	}
	if s.jobState != "done" || s.jobModel != "gemini-transcribe-1" || s.jobLang != "pt-BR" {
		t.Fatalf("job %+v", s)
	}
	if e.whisperN.Load() != 0 {
		t.Fatal("whisper should not be called")
	}
	var n int
	_ = e.db.QueryRow(`SELECT count(*) FROM messages_fts WHERE messages_fts MATCH 'acme'`).Scan(&n)
	if n != 1 {
		t.Fatal("fts missing the gemini transcription")
	}
	_ = e.db.QueryRow(`SELECT count(*) FROM webhook_outbox WHERE event_type='audio_transcribed'`).Scan(&n)
	if n != 1 {
		t.Fatal("webhook audio_transcribed missing")
	}
	if st := e.w.Stats(); st["primary_done"] != int64(1) || st["fallback"] != int64(0) {
		t.Fatalf("%v", st)
	}
	// the transcribed text never goes to the logs
	if strings.Contains(e.logs.String(), "gemini Acme") {
		t.Fatal("transcribed text in the logs")
	}
}

func TestNoKeyUsesWhisperOnly(t *testing.T) {
	e := newGemEnv(t, 60)
	e.w.Primary = nil // without GEMINI_API_KEY startup does not enable the provider
	e.run(t)
	if e.geminiN.Load() != 0 || e.whisperN.Load() != 1 {
		t.Fatal(e.geminiN.Load(), e.whisperN.Load())
	}
	if s := e.stored(t); s.engine != "whisper.cpp" || s.model != "ggml-small-q5_1" || s.language != "pt" || s.jobModel != "ggml-small-q5_1" || s.jobLang != "pt" {
		t.Fatalf("%+v", s)
	}
	if strings.Contains(e.logs.String(), "level=WARN") {
		t.Fatalf("without a key there must be no per-audio warnings: %s", e.logs.String())
	}
	if _, ok := e.w.Stats()["fallback"]; ok {
		t.Fatal("provider stats without a provider")
	}
	// and a Gemini without a key never makes requests
	e.g.APIKey = ""
	if _, err := e.g.Transcribe(context.Background(), filepath.Join(e.w.MediaDir, "cd", "cd", e.sha+".ogg"), sql.NullInt64{}); err == nil || e.geminiN.Load() != 0 {
		t.Fatal("Gemini without a key must not call the API")
	}
}

func TestGeminiFallbackToWhisper(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"429": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(429) },
		"500": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
		"timeout": func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		},
		"invalid json": func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{"steps":[`)) },
		"empty text":   okGemini("   "),
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			e := newGemEnv(t, 60)
			e.setGemini(h)
			e.g.Timeout = 200 * time.Millisecond
			e.run(t)
			if e.geminiN.Load() != 1 || e.whisperN.Load() != 1 {
				t.Fatal(e.geminiN.Load(), e.whisperN.Load())
			}
			s := e.stored(t)
			if s.engine != "whisper.cpp" || s.model != "ggml-small-q5_1" || s.language != "pt" || s.text != "olá do whisper Zentrix" || s.jobState != "done" || s.jobModel != "ggml-small-q5_1" {
				t.Fatalf("%+v", s)
			}
			if !strings.Contains(e.logs.String(), "level=WARN") || !strings.Contains(e.logs.String(), "using whisper") {
				t.Fatalf("missing warning: %s", e.logs.String())
			}
			if st := e.w.Stats(); st["fallback"] != int64(1) || st["last_primary_error"] == "" || st["last_error"] != "" {
				t.Fatalf("%v", st)
			}
		})
	}
}

func TestGeminiTooLargeGoesToWhisper(t *testing.T) {
	e := newGemEnv(t, 60)
	e.g.MaxBytes = 4
	e.run(t)
	if e.geminiN.Load() != 0 || e.whisperN.Load() != 1 || e.stored(t).engine != "whisper.cpp" {
		t.Fatal("file above the inline limit should go straight to whisper")
	}
}

func TestDedupeAcrossEngines(t *testing.T) {
	for _, engine := range []string{"gemini", "whisper.cpp"} {
		e := newGemEnv(t, 60)
		model := map[string]string{"gemini": "gemini-transcribe-1", "whisper.cpp": "ggml-small-q5_1"}[engine]
		if _, err := e.db.Exec(`INSERT INTO media_text (media_sha256, engine, model, language, text, created_ts) VALUES (?,?,?,?,?,1)`,
			e.sha, engine, model, "pt-BR", "já transcrito Foobar"); err != nil {
			t.Fatal(err)
		}
		e.run(t)
		if e.geminiN.Load() != 0 || e.whisperN.Load() != 0 {
			t.Fatalf("%s: re-transcribed", engine)
		}
		s := e.stored(t)
		if s.jobState != "done" || s.jobModel != model || s.jobLang != "pt-BR" || s.engine != engine {
			t.Fatalf("%s: %+v", engine, s)
		}
		var n int
		_ = e.db.QueryRow(`SELECT count(*) FROM media_text`).Scan(&n)
		if n != 1 || e.w.Stats()["deduped"] != int64(1) {
			t.Fatalf("%s: %d rows", engine, n)
		}
	}
}

// The key never appears in logs, stored errors, last_error or Stats — even when the server echoes it.
func TestGeminiKeyNeverLeaks(t *testing.T) {
	e := newGemEnv(t, 60)
	e.whisperOK.Store(false) // whisper also fails → last_error and transcription_jobs.error are filled in
	steps := []http.HandlerFunc{
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(500)
			_, _ = w.Write([]byte(`{"error":"bad key ` + r.Header.Get("x-goog-api-key") + `"}`))
		},
		func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`not json ` + r.Header.Get("x-goog-api-key")))
		},
		func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(429)
			_, _ = w.Write([]byte(testKey))
		},
	}
	for _, h := range steps {
		e.setGemini(h)
		_, _ = e.db.Exec(`UPDATE transcription_jobs SET next_attempt_ts=0`)
		if ok, _ := e.w.RunOne(context.Background()); !ok {
			t.Fatal("job not run")
		}
		var jobErr sql.NullString
		_ = e.db.QueryRow(`SELECT error FROM transcription_jobs`).Scan(&jobErr)
		for what, s := range map[string]string{"logs": e.logs.String(), "stats": fmt.Sprint(e.w.Stats()), "job.error": jobErr.String} {
			if strings.Contains(s, testKey) || strings.Contains(s, "bad key") {
				t.Fatalf("key/body in %s: %s", what, s)
			}
		}
	}
	// network error (server down): *url.Error carries the URL; only the category may leave
	e.g.BaseURL = "http://127.0.0.1:1/v1beta"
	_, _ = e.db.Exec(`UPDATE transcription_jobs SET next_attempt_ts=0, state='queued'`)
	_, _ = e.w.RunOne(context.Background())
	if st := fmt.Sprint(e.w.Stats()); strings.Contains(st, testKey) || !strings.Contains(st, "gemini: network error") {
		t.Fatal(st)
	}
	if strings.Contains(e.logs.String(), testKey) {
		t.Fatal("key in the logs")
	}
	if e.whisperN.Load() != 4 {
		t.Fatalf("whisper should be tried on every failure: %d", e.whisperN.Load())
	}
}
