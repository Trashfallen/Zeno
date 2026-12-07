package main

// Пак звуков беты вшит в программу зашифрованным (soundpack.bin, утилита
// `go run ./tools/beta pack set <папка>`). Ключ открывается только
// сертификатом участника, поэтому пак распаковывается после входа - в
// sounds/pack, откуда его берет Sounds. Один раз на каждый новый пак: метка
// .zeno-pack хранит его отпечаток, удаленные потом файлы сами не вернутся.

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"zeno/internal/beta"
)

//go:embed soundpack.bin
var soundPackBlob []byte

const packMark = ".zeno-pack"

// InstallBetaPack распаковывает пак беты для вошедшего участника.
func (s *Sounds) InstallBetaPack(acc *Account) {
	if len(soundPackBlob) == 0 || acc == nil {
		return
	}
	sum := sha256.Sum256(soundPackBlob)
	mark := hex.EncodeToString(sum[:8])
	if b, err := os.ReadFile(filepath.Join(s.pack, packMark)); err == nil && strings.TrimSpace(string(b)) == mark {
		return
	}
	acc.mu.Lock()
	login, certS := acc.f.Login, acc.f.Cert
	acc.mu.Unlock()
	cert, err := b64.DecodeString(certS)
	if err != nil {
		return
	}
	n, err := unpackSounds(betaUsers, login, cert, soundPackBlob, s.pack)
	if err != nil {
		logf("Звук: пак беты не распакован: %v", err)
		return
	}
	_ = os.WriteFile(filepath.Join(s.pack, packMark), []byte(mark), 0o644)
	logf("Звук: пак беты распакован в %s, файлов %d", s.pack, n)
}

// unpackSounds открывает пак ключом участника и кладет mp3 в dir.
func unpackSounds(f *beta.File, login string, cert, blob []byte, dir string) (int, error) {
	k := f.OpenPackKey(login, cert)
	if k == nil {
		return 0, errNoPackKey
	}
	plain, err := beta.OpenPack(k, blob)
	if err != nil {
		return 0, err
	}
	zr, err := zip.NewReader(bytes.NewReader(plain), int64(len(plain)))
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, err
	}
	n := 0
	for _, zf := range zr.File {
		name := strings.TrimSuffix(strings.ToLower(zf.Name), ".mp3")
		if !soundName.MatchString(name) { // только плоские имена: никаких путей из архива
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return n, err
		}
		var buf bytes.Buffer
		_, err = buf.ReadFrom(rc)
		rc.Close()
		if err != nil {
			return n, err
		}
		if err := writeAtomic(filepath.Join(dir, name+".mp3"), buf.Bytes()); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

type packErr string

func (e packErr) Error() string { return string(e) }

const errNoPackKey = packErr("ключа пака для этой учетной записи нет")
