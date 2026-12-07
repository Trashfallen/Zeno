package beta

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func TestPackKey(t *testing.T) {
	pub, master, _ := ed25519.GenerateKey(rand.Reader)
	f := &File{Master: base64.RawStdEncoding.EncodeToString(pub)}
	e, err := Seal(master, "alpha", "pw-alpha-123456")
	if err != nil {
		t.Fatal(err)
	}
	f.Users = append(f.Users, e)
	k := PackKey()
	r, err := SealPackKey(master, "alpha", k)
	if err != nil {
		t.Fatal(err)
	}
	f.Pack = append(f.Pack, r)
	blob, err := SealPack(k, []byte("zip"))
	if err != nil {
		t.Fatal(err)
	}

	cert, err := f.Login("alpha", "pw-alpha-123456")
	if err != nil {
		t.Fatal(err)
	}
	got := f.OpenPackKey("alpha", cert)
	if !bytes.Equal(got, k) {
		t.Fatal("ключ пака не открылся сертификатом участника")
	}
	if plain, err := OpenPack(got, blob); err != nil || string(plain) != "zip" {
		t.Fatalf("OpenPack: %q %v", plain, err)
	}
	if !bytes.Equal(f.PackKeyAdmin(master), k) {
		t.Fatal("PackKeyAdmin")
	}
	// ключ адреса сервера пак не открывает: другая метка
	f.Relay = []RelayBox{r}
	if f.OpenRelay("alpha", cert) != "" {
		t.Fatal("запись пака открылась как адрес сервера")
	}
	// не вошел, чужой логин, отозван - ключа нет
	if f.OpenPackKey("alpha", nil) != nil || f.OpenPackKey("beta", ed25519.Sign(master, message("beta"))) != nil {
		t.Fatal("ключ пака открылся без своего сертификата")
	}
	f.Revoked = []string{"alpha"}
	if f.OpenPackKey("alpha", cert) != nil {
		t.Fatal("отозванный участник открыл пак")
	}
	// испорченный пак
	blob[len(blob)-1] ^= 1
	if _, err := OpenPack(k, blob); err == nil {
		t.Fatal("испорченный пак открылся")
	}
}
