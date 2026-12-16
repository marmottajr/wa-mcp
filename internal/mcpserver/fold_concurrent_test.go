package mcpserver

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// fold is used by concurrent MCP requests (search_contacts, list_chats, search_messages).
// With a shared x/text transformer, simultaneous calls corrupted the internal state
// (panic "slice bounds out of range" seen in production on 07/12/2026).
func TestFoldConcurrent(t *testing.T) {
	inputs := []string{
		"Ação", "João ÇÁ", "coração coração coração", "ÁÉÍÓÚ àèìòù âêîôû ãõ ñ",
		"Conceição Aparecida", "x", "", "Müller Straße", "İstanbul", "ã" + strings.Repeat("é", 200),
	}
	want := make([]string, len(inputs))
	for i, s := range inputs {
		want[i] = fold(s)
	}
	if want[0] != "acao" || want[1] != "joao ca" {
		t.Fatalf("unexpected fold: %q %q", want[0], want[1])
	}
	var wg sync.WaitGroup
	errs := make(chan string, 64)
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					errs <- fmt.Sprintf("panic in goroutine %d: %v", g, r)
				}
			}()
			for n := 0; n < 3000; n++ {
				i := (g + n) % len(inputs)
				if got := fold(inputs[i]); got != want[i] {
					select {
					case errs <- fmt.Sprintf("divergent result for %q: %q != %q", inputs[i], got, want[i]):
					default:
					}
					return
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}
