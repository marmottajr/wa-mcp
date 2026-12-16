package mcpserver

import (
	"strings"
	"testing"
)

// The group photo image (base64) never goes to tool_calls: any key containing "base64" is masked.
func TestRedactMasksImageBase64(t *testing.T) {
	b64 := strings.Repeat("QUJD", 200) // 800 characters
	in := GroupSetPhotoIn{GroupJID: "120363000000000001@g.us", ImageBase64: b64, Mime: "image/png",
		GroupCommon: GroupCommon{ClientRequestID: "c-1"}}
	out := redact(in)
	if strings.Contains(out, "QUJD") {
		t.Fatalf("base64 in logged arguments: %s", out)
	}
	if !strings.Contains(out, `image_base64":"\u003c800 chars\u003e`) {
		t.Fatalf("image_base64 not masked: %s", out)
	}
	// technical metadata stays visible (diagnostics)
	if !strings.Contains(out, `"mime":"image/png"`) || !strings.Contains(out, `"client_request_id":"c-1"`) {
		t.Fatalf("excessive redaction: %s", out)
	}
}
