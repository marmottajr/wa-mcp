package mcpserver

import (
	"strings"
	"testing"
)

// A imagem da foto do grupo (base64) nunca vai para tool_calls: qualquer chave com "base64" é mascarada.
func TestRedactMasksImageBase64(t *testing.T) {
	b64 := strings.Repeat("QUJD", 200) // 800 caracteres
	in := GroupSetPhotoIn{GroupJID: "120363000000000001@g.us", ImageBase64: b64, Mime: "image/png",
		GroupCommon: GroupCommon{ClientRequestID: "c-1"}}
	out := redact(in)
	if strings.Contains(out, "QUJD") {
		t.Fatalf("base64 nos argumentos registados: %s", out)
	}
	if !strings.Contains(out, `image_base64":"\u003c800 chars\u003e`) {
		t.Fatalf("image_base64 não mascarado: %s", out)
	}
	// metadados técnicos continuam visíveis (diagnóstico)
	if !strings.Contains(out, `"mime":"image/png"`) || !strings.Contains(out, `"client_request_id":"c-1"`) {
		t.Fatalf("redação excessiva: %s", out)
	}
}
