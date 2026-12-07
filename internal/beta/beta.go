// Package beta - доступ к закрытой бете по логину и паролю без сервера.
//
// Для каждого участника администратор подписывает своим закрытым ключом
// сертификат «этот логин в бете» и кладет его в программу зашифрованным ключом,
// выведенным из пароля (Argon2id). В репозитории и в exe лежат только соль и
// шифротекст: пароля там нет, подобрать его перебором при случайном пароле из
// 12 знаков нереально. Публичный ключ администратора тоже в программе - по нему
// пиры проверяют сертификаты друг друга, подделать их без закрытого ключа нельзя.
package beta

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"golang.org/x/crypto/argon2"
)

// File - содержимое beta_users.json.
type File struct {
	Master  string   `json:"master"`  // публичный ключ администратора, base64
	Users   []Entry  `json:"users"`   //
	Revoked []string `json:"revoked"` // отозванные логины: их сертификаты больше не принимаются
	// Bound - сертификаты v2: логин привязан к ключу (ID) участника. Сертификат v1
	// подписывает только логин и лежит в каждом коде дружбы, с ним можно выдать
	// себя за участника со своим ключом. v2 так не подделать.
	Bound []Binding `json:"bound,omitempty"`
	// RequireBound: новых друзей принимать только с сертификатом v2.
	// Включать, когда привязаны все участники.
	RequireBound bool `json:"require_bound,omitempty"`
	// Relay - адрес своего сервера, зашифрованный для каждого участника (см. RelayBox)
	Relay []RelayBox `json:"relay,omitempty"`
	// Pack - ключ вшитого пака звуков, зашифрованный для каждого участника (pack.go)
	Pack []RelayBox `json:"pack,omitempty"`
}

type Binding struct {
	Login string `json:"login"`
	ID    string `json:"id"`   // публичный ключ участника, base64url как в коде дружбы
	Cert  string `json:"cert"` // подпись администратора "zeno-beta-v2|логин|ID"
}

type Entry struct {
	Login string `json:"login"`
	Salt  string `json:"salt"`
	Nonce string `json:"nonce"`
	Box   string `json:"box"` // AES-GCM(ключ из пароля, сертификат)
}

var (
	ErrUnknown = errors.New("неверный логин или пароль")
	ErrRevoked = errors.New("доступ для этого логина отозван")
	b64        = base64.RawStdEncoding
)

// NormLogin: логины без учета регистра и пробелов по краям.
func NormLogin(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

func message(login string) []byte { return []byte("zeno-beta-v1|" + NormLogin(login)) }

func messageV2(login, id string) []byte { return []byte("zeno-beta-v2|" + NormLogin(login) + "|" + id) }

func kek(password string, salt []byte) []byte {
	return argon2.IDKey([]byte(password), salt, 3, 64*1024, 4, 32)
}

func Parse(b []byte) (*File, error) {
	var f File
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	return &f, nil
}

func (f *File) masterKey() ed25519.PublicKey {
	k, err := b64.DecodeString(f.Master)
	if err != nil || len(k) != ed25519.PublicKeySize {
		return nil
	}
	return k
}

// Login проверяет пароль и возвращает сертификат участника.
func (f *File) Login(login, password string) ([]byte, error) {
	login = NormLogin(login)
	if slices.Contains(f.Revoked, login) {
		return nil, ErrRevoked
	}
	for _, e := range f.Users {
		if e.Login != login {
			continue
		}
		salt, err1 := b64.DecodeString(e.Salt)
		nonce, err2 := b64.DecodeString(e.Nonce)
		box, err3 := b64.DecodeString(e.Box)
		if err := errors.Join(err1, err2, err3); err != nil {
			return nil, ErrUnknown
		}
		gcm, err := newGCM(kek(password, salt))
		if err != nil {
			return nil, err
		}
		cert, err := gcm.Open(nil, nonce, box, []byte(login))
		if err != nil || !f.Verify(login, cert) {
			return nil, ErrUnknown
		}
		return cert, nil
	}
	// время ответа не должно выдавать, есть ли такой логин
	kek(password, make([]byte, 16))
	return nil, ErrUnknown
}

// Verify: сертификат подписан администратором и логин не отозван.
func (f *File) Verify(login string, cert []byte) bool {
	k := f.masterKey()
	if k == nil || len(cert) != ed25519.SignatureSize || slices.Contains(f.Revoked, NormLogin(login)) {
		return false
	}
	return ed25519.Verify(k, message(login), cert)
}

// VerifyBound: сертификат v2 выдан именно этому логину с этим ключом и логин не отозван.
func (f *File) VerifyBound(login, id string, cert []byte) bool {
	k := f.masterKey()
	if k == nil || len(cert) != ed25519.SignatureSize || slices.Contains(f.Revoked, NormLogin(login)) {
		return false
	}
	return ed25519.Verify(k, messageV2(login, id), cert)
}

// BoundCert - сертификат v2 для своего логина и ключа или nil, если администратор
// еще не привязал этот ключ.
func (f *File) BoundCert(login, id string) []byte {
	login = NormLogin(login)
	for _, b := range f.Bound {
		if b.Login != login || b.ID != id {
			continue
		}
		if cert, err := b64.DecodeString(b.Cert); err == nil && f.VerifyBound(login, id, cert) {
			return cert
		}
	}
	return nil
}

// Bind выпускает сертификат v2 (для утилиты администратора).
func Bind(master ed25519.PrivateKey, login, id string) Binding {
	login = NormLogin(login)
	return Binding{Login: login, ID: id, Cert: b64.EncodeToString(ed25519.Sign(master, messageV2(login, id)))}
}

// Seal выпускает запись участника (для утилиты администратора).
func Seal(master ed25519.PrivateKey, login, password string) (Entry, error) {
	login = NormLogin(login)
	cert := ed25519.Sign(master, message(login))
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return Entry{}, err
	}
	gcm, err := newGCM(kek(password, salt))
	if err != nil {
		return Entry{}, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return Entry{}, err
	}
	box := gcm.Seal(nil, nonce, cert, []byte(login))
	return Entry{Login: login, Salt: b64.EncodeToString(salt), Nonce: b64.EncodeToString(nonce), Box: b64.EncodeToString(box)}, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// ---------- адрес своего сервера (tools/relay) ----------
//
// Адрес сервера сигналов с ключом доступа хранится здесь же, зашифрованным
// отдельно для каждого участника ключом из его сертификата v1. Сертификат
// открывается только паролем, поэтому до входа в бету Zeno адреса не знает и
// к серверу постучаться не может; в репозитории и в exe - только шифротекст.
// Тот же сертификат лежит в коде дружбы: адрес может прочитать и тот, кому
// участник отдал свой код (то есть другой участник беты).

type RelayBox struct {
	Login string `json:"login"`
	Nonce string `json:"nonce"`
	Box   string `json:"box"`
}

const relayLabel = "zeno-relay-v1|"

// certGCM - шифр участника: ключ из метки и его сертификата v1
func certGCM(label string, cert []byte) (cipher.AEAD, error) {
	k := sha256.Sum256(append([]byte(label), cert...))
	return newGCM(k[:])
}

// sealFor шифрует value для участника login (сертификат считает администратор)
func sealFor(label string, master ed25519.PrivateKey, login string, value []byte) (RelayBox, error) {
	login = NormLogin(login)
	gcm, err := certGCM(label, ed25519.Sign(master, message(login)))
	if err != nil {
		return RelayBox{}, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return RelayBox{}, err
	}
	box := gcm.Seal(nil, nonce, value, []byte(login))
	return RelayBox{Login: login, Nonce: b64.EncodeToString(nonce), Box: b64.EncodeToString(box)}, nil
}

// openFor - запись участника из boxes, открытая его сертификатом; иначе nil
func (f *File) openFor(boxes []RelayBox, label, login string, cert []byte) []byte {
	login = NormLogin(login)
	if !f.Verify(login, cert) {
		return nil
	}
	for _, r := range boxes {
		if r.Login != login {
			continue
		}
		nonce, err1 := b64.DecodeString(r.Nonce)
		box, err2 := b64.DecodeString(r.Box)
		gcm, err3 := certGCM(label, cert)
		if errors.Join(err1, err2, err3) != nil {
			return nil
		}
		v, err := gcm.Open(nil, nonce, box, []byte(login))
		if err != nil {
			return nil
		}
		return v
	}
	return nil
}

// SealRelay шифрует адрес для участника (для утилиты администратора).
func SealRelay(master ed25519.PrivateKey, login, value string) (RelayBox, error) {
	return sealFor(relayLabel, master, login, []byte(value))
}

// OpenRelay - адрес своего сервера для участника с действующим сертификатом, иначе "".
func (f *File) OpenRelay(login string, cert []byte) string {
	return string(f.openFor(f.Relay, relayLabel, login, cert))
}

// RelayAdmin - текущий адрес (для утилиты администратора): открывает первую запись.
func (f *File) RelayAdmin(master ed25519.PrivateKey) string {
	for _, r := range f.Relay {
		if v := f.OpenRelay(r.Login, ed25519.Sign(master, message(r.Login))); v != "" {
			return v
		}
	}
	return ""
}
