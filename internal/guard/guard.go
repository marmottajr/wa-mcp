// Package guard protege contra o disco de dados (ex.: /Volumes/Dock) não estar montado:
// o serviço só corre se existir um ficheiro-sentinela com o ID esperado dentro da pasta de
// dados. Sem disco montado a pasta não existe (ou está vazia) e o serviço recusa arrancar,
// em vez de escrever em silêncio no disco interno.
package guard

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Config vem do ambiente (WA_MCP_SENTINEL_FILE / WA_MCP_SENTINEL_ID). Path vazio = guarda desligada.
type Config struct {
	Path string
	ID   string
}

func FromEnv() Config {
	return Config{Path: os.Getenv("WA_MCP_SENTINEL_FILE"), ID: strings.TrimSpace(os.Getenv("WA_MCP_SENTINEL_ID"))}
}

func (c Config) Enabled() bool { return c.Path != "" }

// Check devolve nil se a guarda está desligada ou se o sentinela existe com o ID certo.
func (c Config) Check() error {
	if !c.Enabled() {
		return nil
	}
	if c.ID == "" {
		return errors.New("WA_MCP_SENTINEL_FILE definido sem WA_MCP_SENTINEL_ID")
	}
	b, err := os.ReadFile(c.Path)
	if err != nil {
		return fmt.Errorf("disco de dados ausente ou sem sentinela (%s): %w", c.Path, err)
	}
	if got := strings.TrimSpace(string(b)); got != c.ID {
		return fmt.Errorf("sentinela %s com ID diferente do esperado (disco errado?)", c.Path)
	}
	return nil
}
