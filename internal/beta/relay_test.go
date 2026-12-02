package beta

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func TestRelayBox(t *testing.T) {
	pub, master, _ := ed25519.GenerateKey(rand.Reader)
	f := &File{Master: base64.RawStdEncoding.EncodeToString(pub)}
	e, err := Seal(master, "Alpha", "pw-alpha-123456")
	if err != nil {
		t.Fatal(err)
	}
	f.Users = append(f.Users, e)
	const url = "zeno+wss://relay.example.test:7000/ws?k=key"
	r, err := SealRelay(master, "alpha", url)
	if err != nil {
		t.Fatal(err)
	}
	f.Relay = append(f.Relay, r)

	cert, err := f.Login("alpha", "pw-alpha-123456")
	if err != nil {
		t.Fatal(err)
	}
	if got := f.OpenRelay("ALPHA", cert); got != url {
		t.Fatalf("OpenRelay = %q", got)
	}
	// без сертификата (не вошел) или с чужим - пусто
	if got := f.OpenRelay("alpha", nil); got != "" {
		t.Fatalf("без сертификата: %q", got)
	}
	other := ed25519.Sign(master, message("beta"))
	if got := f.OpenRelay("beta", other); got != "" {
		t.Fatalf("чужой логин: %q", got)
	}
	if got := f.RelayAdmin(master); got != url {
		t.Fatalf("RelayAdmin = %q", got)
	}
	// отозванный логин адрес больше не получает
	f.Revoked = []string{"alpha"}
	if got := f.OpenRelay("alpha", cert); got != "" {
		t.Fatalf("отозванный: %q", got)
	}
}
