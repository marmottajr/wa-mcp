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
	}
	for _, c := range cases {
		if got := profilePicErr(c.in); !errors.Is(got, c.want) {
			t.Fatalf("%v → %v", c.in, got)
		}
	}
	other := errors.New("x")
	if got := profilePicErr(other); got != other {
		t.Fatalf("generic error altered: %v", got)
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
		t.Fatalf("device not stripped: %v %v", j, err)
	}
	for _, bad := range []string{"status@broadcast", "123@newsletter", "junk"} {
		if _, err := profilePicJID(bad); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	// an invalid JID never reaches the client (which does not even exist here)
	if _, err := (&Adapter{}).GetProfilePicture(context.Background(), "status@broadcast", false); err == nil {
		t.Fatal("broadcast accepted")
	}
	if _, err := (&Adapter{}).GetProfilePicture(context.Background(), "5511999990000@s.whatsapp.net", false); !errors.Is(err, wa.ErrProfilePicNotConnected) {
		t.Fatalf("no client: %v", err)
	}
}
