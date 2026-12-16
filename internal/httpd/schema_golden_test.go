package httpd

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"

	"wa-mcp/internal/contract"
)

// TestToolSchemasGolden: the tools' JSON schemas are stable (Stage 3 criterion 4).
// To update on purpose: UPDATE_GOLDEN=1 go test ./internal/httpd -run Golden
// (regenerates testdata/tools.golden.json and docs/MCP-TOOLS.md).
func TestToolSchemasGolden(t *testing.T) {
	e, _ := setupSend(t) // includes the sending tools (Stage 4)
	ctx := context.Background()
	tok, _, _ := e.keys.Create(ctx, "golden", []string{"read"}, 0)
	s, err := connect(t, e, tok)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	tl, err := s.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	type tool struct {
		Name         string `json:"name"`
		Description  string `json:"description"`
		InputSchema  any    `json:"inputSchema"`
		OutputSchema any    `json:"outputSchema,omitempty"`
	}
	var tools []tool
	for _, x := range tl.Tools {
		tools = append(tools, tool{x.Name, x.Description, x.InputSchema, x.OutputSchema})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i].Name < tools[j].Name })
	got, _ := json.MarshalIndent(tools, "", "  ")
	const golden = "testdata/tools.golden.json"
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		os.MkdirAll("testdata", 0o755)
		if err := os.WriteFile(golden, append(got, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		writeToolsDoc(t, tools)
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatalf("%v (run with UPDATE_GOLDEN=1 to create it)", err)
	}
	if strings.TrimSpace(string(want)) != strings.TrimSpace(string(got)) {
		t.Fatal("tool schemas changed; if intentional: UPDATE_GOLDEN=1 go test ./internal/httpd -run Golden")
	}
}

// manualMarker: everything after it in docs/MCP-TOOLS.md is hand-written and survives regeneration.
const manualMarker = "<!-- MANUAL: everything from this line on is hand-written and preserved by the generator -->"

func writeToolsDoc[T any](t *testing.T, tools []T) {
	var b strings.Builder
	b.WriteString("# MCP tools — wa-mcp\n\n")
	b.WriteString("Generated automatically from the schemas (`UPDATE_GOLDEN=1 go test ./internal/httpd -run Golden`). Do not edit by hand.\n\n")
	b.WriteString("All descriptions end with the fixed notice (quoted verbatim):\n\n> " + contract.UntrustedNotice + "\n\n")
	b.WriteString("Free-form content (text, captions, names, transcriptions, file names, excerpts) always comes inside `untrusted_content` objects; everything else is system metadata.\n\n")
	for _, x := range tools {
		raw, _ := json.Marshal(x)
		var m struct {
			Name         string         `json:"name"`
			Description  string         `json:"description"`
			InputSchema  map[string]any `json:"inputSchema"`
			OutputSchema map[string]any `json:"outputSchema"`
		}
		json.Unmarshal(raw, &m)
		fmt.Fprintf(&b, "## `%s`\n\n%s\n\n", m.Name, strings.TrimSpace(strings.TrimSuffix(m.Description, contract.UntrustedNotice)))
		props, _ := m.InputSchema["properties"].(map[string]any)
		req := map[string]bool{}
		if r, ok := m.InputSchema["required"].([]any); ok {
			for _, x := range r {
				req[fmt.Sprint(x)] = true
			}
		}
		if len(props) == 0 {
			b.WriteString("No parameters.\n\n")
		} else {
			b.WriteString("| Parameter | Type | Req. | Description |\n|---|---|---|---|\n")
			var keys []string
			for k := range props {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				p, _ := props[k].(map[string]any)
				typ := fmt.Sprint(p["type"])
				if typ == "<nil>" {
					typ = "—"
				}
				desc, _ := p["description"].(string)
				r := ""
				if req[k] {
					r = "yes"
				}
				fmt.Fprintf(&b, "| `%s` | %s | %s | %s |\n", k, typ, r, strings.ReplaceAll(desc, "|", "\\|"))
			}
			b.WriteString("\n")
		}
		if op, ok := m.OutputSchema["properties"].(map[string]any); ok {
			var keys []string
			for k := range op {
				keys = append(keys, "`"+k+"`")
			}
			sort.Strings(keys)
			fmt.Fprintf(&b, "Response: %s.\n\n", strings.Join(keys, ", "))
		}
	}
	// the hand-written part (from the marker on) is preserved
	if old, err := os.ReadFile("../../docs/MCP-TOOLS.md"); err == nil {
		if i := strings.Index(string(old), manualMarker); i >= 0 {
			b.WriteString(string(old[i:]))
		}
	}
	if err := os.WriteFile("../../docs/MCP-TOOLS.md", []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
