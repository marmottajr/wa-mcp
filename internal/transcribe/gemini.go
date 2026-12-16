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

// Result is a transcription ready to store: Engine/Model/Language go to media_text and transcription_jobs.
type Result struct {
	Text     string
	Engine   string // "gemini" | "whisper.cpp" (EngineGemini / EngineWhisper)
	Model    string
	Language string // empty = automatic detection (stored as NULL)
}

// Provider is an optional primary transcriber (currently only Gemini). If it fails, the worker falls back to the local
// whisper.cpp in the same job. Returned errors must be generic: they go to logs and must never contain
// credentials, response bodies or transcribed text.
type Provider interface {
	Name() string
	Transcribe(ctx context.Context, path string, dur sql.NullInt64) (Result, error)
}

const (
	EngineWhisper = "whisper.cpp"
	EngineGemini  = "gemini"

	DefaultGeminiBaseURL = "https://generativelanguage.googleapis.com/v1beta"
	DefaultGeminiModel   = "gemini-transcribe-1"
	// DefaultGeminiMaxBytes: the audio is sent inline in base64 (+33 %); above this it goes straight to whisper so the
	// request stays below the ~20 MB accepted inline.
	DefaultGeminiMaxBytes = 15_000_000
	// GeminiDiarizationMaxSeconds: diarization is only supported for audio up to 15 min.
	GeminiDiarizationMaxSeconds = 900
	GeminiMaxVocabulary         = 1000
)

// ErrTooLarge: the file exceeds the inline limit; this is not a failure (the worker uses whisper without a warning).
var ErrTooLarge = errors.New("gemini: audio above the inline limit")

// Gemini transcribes with the Gemini API (REST, interactions endpoint), audio inline in base64. No SDK.
// The key only goes in the x-goog-api-key header: never in the URL, logs, errors or statistics.
type Gemini struct {
	APIKey        string
	Model         string   // default gemini-transcribe-1
	BaseURL       string   // default DefaultGeminiBaseURL (configurable for tests)
	LanguageCodes []string // empty = automatic detection
	Vocabulary    []string // custom_vocabulary; empty = omitted
	Diarization   bool
	Timeout       time.Duration // per request; 0 = 5 min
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

// mimeFor infers the mime_type from the extension (default audio/ogg: WhatsApp voice notes are Ogg/Opus).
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
	default: // .ogg, .opus, .oga and unknown ones
		return "audio/ogg"
	}
}

type geminiMode struct {
	// ALWAYS "verbatim". Do NOT use "smart": in a real test it cut dialogue transcriptions right after the second
	// person's first utterance, and smart mode does not accept diarization_mode.
	Type            string `json:"type"`
	DiarizationMode string `json:"diarization_mode,omitempty"`
}

type geminiInput struct {
	Type     string `json:"type"`
	Data     string `json:"data"` // base64 of the file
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

// buildRequest builds the JSON body. Diarization is only sent when enabled AND the known duration is ≤ 15 min.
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
		return Result{}, errors.New("gemini: no key")
	}
	maxB := g.MaxBytes
	if maxB <= 0 {
		maxB = DefaultGeminiMaxBytes
	}
	if fi, err := os.Stat(path); err != nil {
		return Result{}, errors.New("gemini: unreadable audio")
	} else if fi.Size() > maxB {
		return Result{}, ErrTooLarge
	}
	audio, err := os.ReadFile(path)
	if err != nil {
		return Result{}, errors.New("gemini: unreadable audio")
	}
	body, err := g.buildRequest(audio, mimeFor(path), dur)
	if err != nil {
		return Result{}, errors.New("gemini: invalid request")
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
		return Result{}, errors.New("gemini: invalid base URL")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-goog-api-key", g.APIKey)
	hc := g.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		// *url.Error carries the URL and transport details: only the category is returned
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return Result{}, errors.New("gemini: timeout")
		}
		if errors.Is(err, context.Canceled) {
			return Result{}, errors.New("gemini: canceled")
		}
		return Result{}, errors.New("gemini: network error")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode != http.StatusOK {
		return Result{}, fmt.Errorf("gemini: http %d", resp.StatusCode) // without the body (it may echo data)
	}
	if err != nil {
		return Result{}, errors.New("gemini: response interrupted")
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

// parseGemini extracts the text from the REST response: output_text if present, otherwise steps[].content[].text.
// With 2+ distinct speakers in the word_info annotations the text becomes "Falante N: ..." (Portuguese for "Speaker N") per line.
func parseGemini(b []byte) (string, error) {
	var r geminiResponse
	if err := json.Unmarshal(b, &r); err != nil {
		return "", errors.New("gemini: invalid response")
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
	// speakers in order of appearance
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
			case cur == "": // speakerless segments at the start are assigned to the first speaker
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
		_ = json.Unmarshal(r.OutputText, &out) // non-string: ignore and use the steps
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
		return "", errors.New("gemini: empty text")
	}
	return out, nil
}
