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

// TestToolSchemasGolden: os schemas JSON das ferramentas são estáveis (critério 4 da Etapa 3).
// Para atualizar de propósito: UPDATE_GOLDEN=1 go test ./internal/httpd -run Golden
// (regenera testdata/tools.golden.json e docs/MCP-TOOLS.md).
func TestToolSchemasGolden(t *testing.T) {
	e, _ := setupSend(t) // inclui as ferramentas de envio (Etapa 4)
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
		t.Fatalf("%v (corre com UPDATE_GOLDEN=1 para criar)", err)
	}
	if strings.TrimSpace(string(want)) != strings.TrimSpace(string(got)) {
		t.Fatal("schemas das ferramentas mudaram; se for intencional: UPDATE_GOLDEN=1 go test ./internal/httpd -run Golden")
	}
}

// manualMarker: tudo o que vem depois em docs/MCP-TOOLS.md é escrito à mão e sobrevive à regeneração.
const manualMarker = "<!-- MANUAL: o conteúdo a partir desta linha é escrito à mão e preservado pelo gerador -->"

func writeToolsDoc[T any](t *testing.T, tools []T) {
	var b strings.Builder
	b.WriteString("# Ferramentas MCP — wa-mcp\n\n")
	b.WriteString("Gerado automaticamente a partir dos schemas (`UPDATE_GOLDEN=1 go test ./internal/httpd -run Golden`). Não editar à mão.\n\n")
	b.WriteString("Todas as descrições terminam com o aviso fixo:\n\n> " + contract.UntrustedNotice + "\n\n")
	b.WriteString("Conteúdo livre (texto, legendas, nomes, transcrições, nomes de ficheiro, excertos) vem sempre dentro de objetos `untrusted_content`; o resto são metadados do sistema.\n\n")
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
			b.WriteString("Sem parâmetros.\n\n")
		} else {
			b.WriteString("| Parâmetro | Tipo | Obrig. | Descrição |\n|---|---|---|---|\n")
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
					r = "sim"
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
			fmt.Fprintf(&b, "Resposta: %s.\n\n", strings.Join(keys, ", "))
		}
	}
	// a parte escrita à mão (a partir do marcador) é preservada
	if old, err := os.ReadFile("../../docs/MCP-TOOLS.md"); err == nil {
		if i := strings.Index(string(old), manualMarker); i >= 0 {
			b.WriteString(string(old[i:]))
		}
	}
	if err := os.WriteFile("../../docs/MCP-TOOLS.md", []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
