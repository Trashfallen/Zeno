package beta

// ---------- пак звуков только для участников ----------
//
// Пак (zip с mp3) вшит в программу зашифрованным одним случайным ключом
// (soundpack.bin в корне проекта). Сам ключ хранится в beta_users.json полем
// pack - зашифрованным для каждого участника ключом из его сертификата, как
// адрес своего сервера (RelayBox). До входа в бету пак не открыть: в
// репозитории и в exe только шифротекст.

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
)

const packLabel = "zeno-pack-v1|"

// PackKey - новый случайный ключ пака.
func PackKey() []byte {
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		panic(err)
	}
	return k
}

// SealPack шифрует пак ключом k: nonce || AES-GCM.
func SealPack(k, plain []byte) ([]byte, error) {
	gcm, err := newGCM(k)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plain, []byte(packLabel)), nil
}

// OpenPack расшифровывает пак ключом k.
func OpenPack(k, blob []byte) ([]byte, error) {
	gcm, err := newGCM(k)
	if err != nil {
		return nil, err
	}
	if len(blob) < gcm.NonceSize() {
		return nil, errors.New("пак звуков поврежден")
	}
	return gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], []byte(packLabel))
}

// SealPackKey шифрует ключ пака для участника (для утилиты администратора).
func SealPackKey(master ed25519.PrivateKey, login string, k []byte) (RelayBox, error) {
	return sealFor(packLabel, master, login, k)
}

// OpenPackKey - ключ пака для участника с действующим сертификатом, иначе nil.
func (f *File) OpenPackKey(login string, cert []byte) []byte {
	return f.openFor(f.Pack, packLabel, login, cert)
}

// PackKeyAdmin - текущий ключ пака (для утилиты администратора).
func (f *File) PackKeyAdmin(master ed25519.PrivateKey) []byte {
	for _, r := range f.Pack {
		if k := f.OpenPackKey(r.Login, ed25519.Sign(master, message(r.Login))); k != nil {
			return k
		}
	}
	return nil
}
