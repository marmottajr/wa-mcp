// Package guard protects against the data disk (e.g. /Volumes/<data-disk>) not being mounted:
// the service only runs if a sentinel file with the expected ID exists inside the data
// folder. Without the disk mounted the folder does not exist (or is empty) and the service refuses to start,
// instead of silently writing to the internal disk.
package guard

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// Config comes from the environment (WA_MCP_SENTINEL_FILE / WA_MCP_SENTINEL_ID). Empty Path = guard disabled.
type Config struct {
	Path string
	ID   string
}

func FromEnv() Config {
	return Config{Path: os.Getenv("WA_MCP_SENTINEL_FILE"), ID: strings.TrimSpace(os.Getenv("WA_MCP_SENTINEL_ID"))}
}

func (c Config) Enabled() bool { return c.Path != "" }

// Check returns nil if the guard is disabled or if the sentinel exists with the right ID.
func (c Config) Check() error {
	if !c.Enabled() {
		return nil
	}
	if c.ID == "" {
		return errors.New("WA_MCP_SENTINEL_FILE set without WA_MCP_SENTINEL_ID")
	}
	b, err := os.ReadFile(c.Path)
	if err != nil {
		return fmt.Errorf("data disk missing or without sentinel (%s): %w", c.Path, err)
	}
	if got := strings.TrimSpace(string(b)); got != c.ID {
		return fmt.Errorf("sentinel %s has an unexpected ID (wrong disk?)", c.Path)
	}
	return nil
}
