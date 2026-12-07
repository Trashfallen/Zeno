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

func TestOpenSounds(t *testing.T) {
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
	m, err := openSounds(f, "alpha", cert, blob)
	if err != nil || len(m) != 2 || string(m["ring-a"]) != "Ring-A.MP3" || string(m["connect"]) != "connect.mp3" {
		t.Fatalf("открыто %v, %v; ждали connect и ring-a", m, err)
	}
	if _, err := openSounds(f, "alpha", nil, blob); err == nil {
		t.Fatal("без сертификата пак открылся")
	}

	// пак в памяти: имена видны Sounds, на диске ничего не появляется
	dir := t.TempDir()
	s := &Sounds{pack: filepath.Join(dir, "pack"), players: map[string]*memPlayer{}}
	os.MkdirAll(s.pack, 0o755)
	// прежняя распаковка: совпадающий файл и метка удаляются, свой звук остается
	os.WriteFile(filepath.Join(s.pack, "connect.mp3"), m["connect"], 0o644)
	os.WriteFile(filepath.Join(s.pack, "ring-a.mp3"), []byte("свой звонок"), 0o644)
	os.WriteFile(filepath.Join(s.pack, packMark), []byte("x"), 0o644)
	s.mem.Store(&m)
	if n := s.dropUnpacked(m); n != 1 {
		t.Fatalf("удалено %d, ждали 1", n)
	}
	ents, _ := os.ReadDir(s.pack)
	if len(ents) != 1 || ents[0].Name() != "ring-a.mp3" {
		t.Fatalf("в папке пака осталось %v", ents)
	}
	if got := s.packFile("connect"); got != memPrefix+"connect" {
		t.Fatalf("connect: %q", got)
	}
	if got := s.packFile("ring-a"); got != filepath.Join(s.pack, "ring-a.mp3") {
		t.Fatalf("свой файл должен быть важнее пака: %q", got)
	}
	if got := s.packFiles("ring-"); len(got) != 2 {
		t.Fatalf("мелодии: %v", got)
	}
	s.DropBetaPack()
	if s.packFile("connect") != "" {
		t.Fatal("после выхода звук пака остался")
	}
}
