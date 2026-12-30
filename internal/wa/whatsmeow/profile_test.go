package whatsmeow

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"go.mau.fi/whatsmeow"

	"wa-mcp/internal/wa"
)

func TestOwnProfileGuardsAndErrors(t *testing.T) {
	ctx, a := context.Background(), &Adapter{}
	if _, err := a.SetOwnPushName(ctx, ""); !errors.Is(err, wa.ErrProfileRejected) {
		t.Fatalf("nome vazio: %v", err)
	}
	if err := a.SetOwnStatusMessage(ctx, ""); !errors.Is(err, wa.ErrProfileRejected) {
		t.Fatalf("recado vazio: %v", err)
	}
	if _, err := a.SetOwnPushName(ctx, "x"); !errors.Is(err, wa.ErrProfilePicNotConnected) {
		t.Fatalf("sem cliente: %v", err)
	}
	if err := a.SetOwnStatusMessage(ctx, "x"); !errors.Is(err, wa.ErrProfilePicNotConnected) {
		t.Fatalf("sem cliente: %v", err)
	}
	if !errors.Is(profileErr(whatsmeow.ErrIQNotAcceptable), wa.ErrProfileRejected) || !errors.Is(profileErr(whatsmeow.ErrNotConnected), wa.ErrProfilePicNotConnected) || profileErr(nil) != nil {
		t.Fatal("tradução de erros")
	}
	if patchAccepted(nil) || patchAccepted(whatsmeow.ErrAppStateUpdate) || !patchAccepted(fmt.Errorf("failed to fetch app state after sending update: %w", errors.New("x"))) {
		t.Fatal("patchAccepted")
	}
}
