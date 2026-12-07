package main

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"

	"zeno/internal/beta"
)

func TestUnpackSounds(t *testing.T) {
	pub, master, _ := ed25519.GenerateKey(rand.Reader)
	f := &beta.File{Master: base64.RawStdEncoding.EncodeToString(pub)}
	e, err := beta.Seal(master, "alpha", "pw-alpha-123456")
	if err != nil {
		t.Fatal(err)
	}
	f.Users = append(f.Users, e)
	k := beta.PackKey()
	r, _ := beta.SealPackKey(master, "alpha", k)
	f.Pack = append(f.Pack, r)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range []string{"connect.mp3", "Ring-A.MP3", "../evil.mp3", "sub/dir.mp3", "notes.txt"} {
		w, _ := zw.Create(name)
		w.Write([]byte(name))
	}
	zw.Close()
	blob, _ := beta.SealPack(k, buf.Bytes())

	cert, err := f.Login("alpha", "pw-alpha-123456")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(t.TempDir(), "pack")
	n, err := unpackSounds(f, "alpha", cert, blob, dir)
	if err != nil || n != 2 {
		t.Fatalf("распаковано %d, %v; ждали 2 (connect, ring-a)", n, err)
	}
	ents, _ := os.ReadDir(dir)
	if len(ents) != 2 {
		t.Fatalf("в папке %d файлов", len(ents))
	}
	if _, err := os.Stat(filepath.Join(dir, "ring-a.mp3")); err != nil {
		t.Fatal("ring-a.mp3 нет")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "evil.mp3")); err == nil {
		t.Fatal("файл из архива вышел за папку пака")
	}
	if _, err := unpackSounds(f, "alpha", nil, blob, dir); err == nil {
		t.Fatal("без сертификата пак открылся")
	}
}
