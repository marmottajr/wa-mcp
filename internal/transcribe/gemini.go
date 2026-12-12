package transcribe

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Result é uma transcrição pronta a gravar: Engine/Model/Language vão para media_text e transcription_jobs.
type Result struct {
	Text     string
	Engine   string // "gemini" | "whisper.cpp" (EngineGemini / EngineWhisper)
	Model    string
	Language string // vazio = deteção automática (gravado como NULL)
}

// Provider é um transcritor principal opcional (hoje só o Gemini). Se falhar, o worker cai no whisper.cpp
// local no mesmo job. Os erros devolvidos têm de ser genéricos: vão para logs e nunca podem conter
// credenciais, corpos de resposta nem texto transcrito.
type Provider interface {
	Name() string
	Transcribe(ctx context.Context, path string, dur sql.NullInt64) (Result, error)
}

const (
	EngineWhisper = "whisper.cpp"
	EngineGemini  = "gemini"

	DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	DefaultGeminiModel   = "gemini-transcribe-1"
	// DefaultGeminiMaxBytes: o áudio vai inline em base64 (+33 %); acima disto vai direto ao whisper para o
	// pedido ficar abaixo dos ~20 MB aceites inline.
	DefaultGeminiMaxBytes = 15_000_000
	// GeminiDiarizationMaxSeconds: a diarização só é suportada em áudios até 15 min.
	GeminiDiarizationMaxSeconds = 900
	GeminiMaxVocabulary         = 1000
)

// ErrTooLarge: o ficheiro excede o limite inline; não é uma falha (o worker usa o whisper sem aviso).
var ErrTooLarge = errors.New("gemini: áudio acima do limite inline")

// Gemini transcreve com a Gemini API (REST, endpoint interactions), áudio inline em base64. Sem SDK.
// A chave só vai no cabeçalho x-goog-api-key: nunca na URL, em logs, erros ou estatísticas.
type Gemini struct {
	APIKey        string
	Model         string   // omissão gemini-transcribe-1
	BaseURL       string   // omissão DefaultGeminiBaseURL (configurável para testes)
	LanguageCodes []string // vazio = deteção automática
	Vocabulary    []string // custom_vocabulary; vazio = omitido
	Diarization   bool
	Timeout       time.Duration // por pedido; 0 = 5 min
	MaxBytes      int64         // 0 = DefaultGeminiMaxBytes
	HTTP          *http.Client
}

func (g *Gemini) Name() string { return EngineGemini }

func (g *Gemini) model() string {
	if g.Model == "" {
		return DefaultGeminiModel
	}
	return g.Model
}

// mimeFor deduz o mime_type pela extensão (omissão audio/ogg: as notas de voz do WhatsApp são Ogg/Opus).
func mimeFor(path string) string {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".mp3":
		return "audio/mpeg"
	case ".m4a", ".mp4":
		return "audio/m4a"
	case ".wav":
		return "audio/wav"
	case ".aac":
		return "audio/aac"
	case ".webm":
		return "audio/webm"
	case ".flac":
		return "audio/flac"
	default: // .ogg, .opus, .oga e desconhecidas
		return "audio/ogg"
	}
}

type geminiMode struct {
	// SEMPRE "verbatim". NÃO usar "smart": em teste real cortou transcrições de diálogo logo após a primeira
	// fala da segunda pessoa, e o modo smart não aceita diarization_mode.
	Type            string `json:"type"`
	DiarizationMode string `json:"diarization_mode,omitempty"`
}

type geminiInput struct {
	Type     string `json:"type"`
	Data     string `json:"data"` // base64 do ficheiro
	MimeType string `json:"mime_type"`
}

type geminiRequest struct {
	Model            string        `json:"model"`
	Input            []geminiInput `json:"input"`
	GenerationConfig struct {
		TranscriptionConfig struct {
			LanguageCodes    []string   `json:"language_codes,omitempty"`
			CustomVocabulary []string   `json:"custom_vocabulary,omitempty"`
			Mode             geminiMode `json:"mode"`
		} `json:"transcription_config"`
	} `json:"generation_config"`
}

// buildRequest monta o corpo JSON. A diarização só vai quando ligada E a duração conhecida é ≤ 15 min.
func (g *Gemini) buildRequest(audio []byte, mime string, dur sql.NullInt64) ([]byte, error) {
	var r geminiRequest
	r.Model = g.model()
	r.Input = []geminiInput{{Type: "audio", Data: base64.StdEncoding.EncodeToString(audio), MimeType: mime}}
	tc := &r.GenerationConfig.TranscriptionConfig
	tc.LanguageCodes = g.LanguageCodes
	tc.CustomVocabulary = g.Vocabulary
	tc.Mode.Type = "verbatim"
	if g.Diarization && dur.Valid && dur.Int64 > 0 && dur.Int64 <= GeminiDiarizationMaxSeconds {
		tc.Mode.DiarizationMode = "speaker"
	}
	return json.Marshal(r)
}

func (g *Gemini) Transcribe(ctx context.Context, path string, dur sql.NullInt64) (Result, error) {
	if g.APIKey == "" {
		return Result{}, errors.New("gemini: sem chave")
	}
	maxB := g.MaxBytes
	if maxB <= 0 {
		maxB = DefaultGeminiMaxBytes
	}
	if fi, err := os.Stat(path); err != nil {
		return Result{}, errors.New("gemini: áudio ilegível")
	} else if fi.Size() > maxB {
		return Result{}, ErrTooLarge
	}
	audio, err := os.ReadFile(path)
	if err != nil {
		return Result{}, errors.New("gemini: áudio ilegível")
	}
	body, err := g.buildRequest(audio, mimeFor(path), dur)
	if err != nil {
		return Result{}, errors.New("gemini: pedido inválido")
	}
	timeout := g.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	base := g.BaseURL
	if base == "" {
		base = DefaultGeminiBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/interactions", bytes.NewReader(body))
	if err != nil {
		return Result{}, errors.New("gemini: URL base inválido")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", g.APIKey)
	hc := g.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		// o *url.Error traz o URL e detalhes de transporte: devolve-se só a categoria
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Result{}, errors.New("gemini: timeout")
		}
		if errors.Is(err, context.Canceled) {
			return Result{}, errors.New("gemini: cancelado")
		}
		return Result{}, errors.New("gemini: erro de rede")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("gemini: http %d", resp.StatusCode) // sem o corpo (pode ecoar dados)
	}
	if err != nil {
		return Result{}, errors.New("gemini: resposta interrompida")
	}
	text, err := parseGemini(b)
	if err != nil {
		return Result{}, err
	}
	return Result{Text: text, Engine: EngineGemini, Model: g.model(), Language: strings.Join(g.LanguageCodes, ",")}, nil
}

type geminiResponse struct {
	OutputText json.RawMessage `json:"output_text"`
	Steps      []struct {
		Content []struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			Annotations []struct {
				Type    string `json:"type"`
				Text    string `json:"text"`
				Speaker string `json:"speaker"`
			} `json:"annotations"`
		} `json:"content"`
	} `json:"steps"`
}

// parseGemini extrai o texto da resposta REST: output_text se existir, senão steps[].content[].text.
// Com 2+ falantes distintos nas anotações word_info o texto fica "Falante N: ..." por linha.
func parseGemini(b []byte) (string, error) {
	var r geminiResponse
	if err := json.Unmarshal(b, &r); err != nil {
		return "", errors.New("gemini: resposta inválida")
	}
	type seg struct{ speaker, text string }
	var segs []seg
	var parts []string
	for _, s := range r.Steps {
		for _, c := range s.Content {
			if t := strings.TrimSpace(c.Text); t != "" && (c.Type == "" || c.Type == "text") {
				parts = append(parts, t)
			}
			for _, a := range c.Annotations {
				if a.Type == "word_info" && strings.TrimSpace(a.Text) != "" {
					segs = append(segs, seg{strings.TrimSpace(a.Speaker), strings.TrimSpace(a.Text)})
				}
			}
		}
	}
	// falantes por ordem de aparecimento
	num := map[string]int{}
	for _, s := range segs {
		if s.speaker != "" && num[s.speaker] == 0 {
			num[s.speaker] = len(num) + 1
		}
	}
	if len(num) >= 2 {
		var lines []string
		cur, buf := "", []string(nil)
		flush := func() {
			if len(buf) > 0 {
				label := "Falante ?"
				if n := num[cur]; n > 0 {
					label = fmt.Sprintf("Falante %d", n)
				}
				lines = append(lines, label+": "+strings.Join(buf, " "))
			}
			buf = nil
		}
		for _, s := range segs {
			switch {
			case s.speaker == "" || s.speaker == cur:
			case cur == "": // segmentos sem falante no início ficam com o primeiro falante
				cur = s.speaker
			default:
				flush()
				cur = s.speaker
			}
			buf = append(buf, s.text)
		}
		flush()
		return strings.Join(lines, "\n"), nil
	}
	var out string
	if len(r.OutputText) > 0 {
		_ = json.Unmarshal(r.OutputText, &out) // não-string: ignora e usa os steps
		out = strings.TrimSpace(out)
	}
	if out == "" {
		out = strings.TrimSpace(strings.Join(parts, "\n"))
	}
	if out == "" && len(segs) > 0 {
		t := make([]string, len(segs))
		for i, s := range segs {
			t[i] = s.text
		}
		out = strings.Join(t, " ")
	}
	if out == "" {
		return "", errors.New("gemini: texto vazio")
	}
	return out, nil
}
