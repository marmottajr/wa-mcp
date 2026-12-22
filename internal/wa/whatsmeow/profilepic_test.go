package whatsmeow

import (
	"context"
	"errors"
	"testing"

	"go.mau.fi/whatsmeow"

	"wa-mcp/internal/wa"
)

func TestProfilePicErrMapping(t *testing.T) {
	cases := []struct {
		in   error
		want error
	}{
		{whatsmeow.ErrProfilePictureNotSet, wa.ErrProfilePicNotSet},
		{whatsmeow.ErrProfilePictureUnauthorized, wa.ErrProfilePicUnauthorized},
		{whatsmeow.ErrNotConnected, wa.ErrProfilePicNotConnected},
		{whatsmeow.ErrNotLoggedIn, wa.ErrProfilePicNotConnected},
		{whatsmeow.ErrInvalidImageFormat, wa.ErrProfilePicInvalidImage},
	}
	for _, c := range cases {
		if got := profilePicErr(c.in); !errors.Is(got, c.want) {
			t.Fatalf("%v → %v", c.in, got)
		}
	}
	other := errors.New("x")
	if got := profilePicErr(other); got != other {
		t.Fatalf("erro genérico alterado: %v", got)
	}
	if profilePicErr(nil) != nil {
		t.Fatal("nil")
	}
}

func TestProfilePicJID(t *testing.T) {
	for _, ok := range []string{"5511999990000@s.whatsapp.net", "111111111111111@lid", "grupoA@g.us"} {
		if _, err := profilePicJID(ok); err != nil {
			t.Fatalf("%s: %v", ok, err)
		}
	}
	j, err := profilePicJID("5511999990000:12@s.whatsapp.net")
	if err != nil || j.Device != 0 {
		t.Fatalf("dispositivo não removido: %v %v", j, err)
	}
	for _, bad := range []string{"status@broadcast", "123@newsletter", "lixo"} {
		if _, err := profilePicJID(bad); err == nil {
			t.Fatalf("%s aceite", bad)
		}
	}
	// JID inválido nunca chega ao cliente (que aqui nem existe)
	if _, err := (&Adapter{}).GetProfilePicture(context.Background(), "status@broadcast", false); err == nil {
		t.Fatal("broadcast aceite")
	}
	if _, err := (&Adapter{}).GetProfilePicture(context.Background(), "5511999990000@s.whatsapp.net", false); !errors.Is(err, wa.ErrProfilePicNotConnected) {
		t.Fatalf("sem cliente: %v", err)
	}
}

// An empty image must never reach whatsmeow (nil would remove the photo).
func TestSetOwnProfilePhotoGuards(t *testing.T) {
	for _, b := range [][]byte{nil, {}} {
		if _, err := (&Adapter{}).SetOwnProfilePhoto(context.Background(), b); !errors.Is(err, wa.ErrProfilePicInvalidImage) {
			t.Fatalf("empty image: %v", err)
		}
	}
	if _, err := (&Adapter{}).SetOwnProfilePhoto(context.Background(), []byte{1}); !errors.Is(err, wa.ErrProfilePicNotConnected) {
		t.Fatalf("no client: %v", err)
	}
}
