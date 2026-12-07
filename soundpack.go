package main

// Пак звуков беты вшит в программу зашифрованным (soundpack.bin, утилита
// `go run ./tools/beta pack set <папка>`). Ключ открывается только
// сертификатом участника, поэтому пак открывается после входа - и только в
// память (Sounds.mem): mp3 на диск не попадают. Прежние версии распаковывали
// пак в sounds/pack - такие файлы при загрузке удаляются, свои звуки
// пользователя (другое содержимое) остаются.

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	_ "embed"
	"os"
	"path/filepath"
	"strings"

	"zeno/internal/beta"
)

//go:embed soundpack.bin
var soundPackBlob []byte

// метка распаковки прежних версий
const packMark = ".zeno-pack"

// LoadBetaPack открывает пак беты в память для вошедшего участника.
func (s *Sounds) LoadBetaPack(acc *Account) {
	if len(soundPackBlob) == 0 || acc == nil {
		return
	}
	acc.mu.Lock()
	login, certS := acc.f.Login, acc.f.Cert
	acc.mu.Unlock()
	cert, err := b64.DecodeString(certS)
	if err != nil {
		return
	}
	m, err := openSounds(betaUsers, login, cert, soundPackBlob)
	if err != nil {
		if err != errNoPackKey {
			logf("Звук: пак беты не открылся: %v", err)
		}
		return
	}
	s.mem.Store(&m)
	logf("Звук: пак беты в памяти, звуков %d; старых файлов убрано %d", len(m), s.dropUnpacked(m))
}

// DropBetaPack забывает пак беты (выход из учетной записи).
func (s *Sounds) DropBetaPack() {
	s.mem.Store(nil)
	for _, a := range []string{"zring", "zout", "zfx", "zmsg"} {
		s.stopMem(a)
	}
}

// dropUnpacked удаляет из папки пака mp3, совпадающие с паком беты байт в байт
func (s *Sounds) dropUnpacked(m map[string][]byte) int {
	n := 0
	for name, data := range m {
		p := filepath.Join(s.pack, name+".mp3")
		b, err := os.ReadFile(p)
		if err != nil || sha256.Sum256(b) != sha256.Sum256(data) {
			continue
		}
		if os.Remove(p) == nil {
			n++
		}
	}
	_ = os.Remove(filepath.Join(s.pack, packMark))
	return n
}

// openSounds открывает пак ключом участника: имя (без .mp3) -> mp3
func openSounds(f *beta.File, login string, cert, blob []byte) (map[string][]byte, error) {
	k := f.OpenPackKey(login, cert)
	if k == nil {
		return nil, errNoPackKey
	}
	plain, err := beta.OpenPack(k, blob)
	if err != nil {
		return nil, err
	}
	zr, err := zip.NewReader(bytes.NewReader(plain), int64(len(plain)))
	if err != nil {
		return nil, err
	}
	m := map[string][]byte{}
	for _, zf := range zr.File {
		name := strings.TrimSuffix(strings.ToLower(zf.Name), ".mp3")
		if !soundName.MatchString(name) { // только плоские имена
			continue
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, err
		}
		var buf bytes.Buffer
		_, err = buf.ReadFrom(rc)
		rc.Close()
		if err != nil {
			return nil, err
		}
		m[name] = buf.Bytes()
	}
	return m, nil
}

type packErr string

func (e packErr) Error() string { return string(e) }

const errNoPackKey = packErr("ключа пака для этой учетной записи нет")
