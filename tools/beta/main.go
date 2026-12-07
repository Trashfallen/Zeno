// Утилита администратора закрытой беты: выдает и отзывает доступ.
//
//	go run ./tools/beta add <логин>...   новый участник, печатает пароль
//	go run ./tools/beta passwd <логин>   новый пароль (старый перестает работать в новых сборках)
//	go run ./tools/beta remove <логин>   отозвать доступ
//	go run ./tools/beta bind <код дружбы>...   привязать логин к ключу участника (сертификат v2)
//	go run ./tools/beta strict on|off    принимать новых друзей только с сертификатом v2
//	go run ./tools/beta relay set        адрес своего сервера (zeno+wss://...) из stdin, для всех участников
//	go run ./tools/beta relay show|clear
//	go run ./tools/beta pack set <папка>  пак звуков (*.mp3) только для участников: soundpack.bin + ключ в beta_users.json
//	go run ./tools/beta pack clear
//	go run ./tools/beta list
//
// Сертификат v1 подписывает только логин, с ним можно выдать себя за участника.
// Порядок перехода: участники обновляются, присылают свои коды дружбы, по каждому
// bind, выпуск версии; когда привязаны все - strict on и еще один выпуск.
//
// Меняет beta_users.json в корне проекта (он вшивается в программу при сборке).
// Закрытый ключ администратора лежит вне репозитория: %APPDATA%\Zeno-admin\master.key
// (или ZENO_ADMIN_KEY). Без него новых участников не выпустить - сделайте копию.
package main

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"zeno/internal/beta"
)

const usersFile = "beta_users.json"

func keyPath() string {
	if p := os.Getenv("ZENO_ADMIN_KEY"); p != "" {
		return p
	}
	dir, _ := os.UserConfigDir()
	return filepath.Join(dir, "Zeno-admin", "master.key")
}

func main() {
	if len(os.Args) < 2 {
		fmt.Println("команды: add <логин>..., passwd <логин>, remove <логин>, bind <код дружбы>..., strict on|off, relay set|show|clear, pack set <папка>|clear, list")
		os.Exit(2)
	}
	f, err := load()
	if err != nil {
		fail(err)
	}
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "list":
		for _, u := range f.Users {
			n := 0
			for _, b := range f.Bound {
				if b.Login == u.Login {
					n++
				}
			}
			fmt.Printf("%-16s ключей привязано: %d\n", u.Login, n)
		}
		for _, r := range f.Revoked {
			fmt.Println(r, "(отозван)")
		}
		fmt.Println("строгая проверка (strict):", f.RequireBound)
		return
	case "bind":
		master, err := masterKey(f)
		if err != nil {
			fail(err)
		}
		if len(args) == 0 {
			fail(errors.New("укажите код дружбы участника"))
		}
		for _, code := range args {
			login, id, err := parseFriendCode(code)
			if err != nil {
				fail(err)
			}
			if !slices.ContainsFunc(f.Users, func(e beta.Entry) bool { return e.Login == login }) || slices.Contains(f.Revoked, login) {
				fail(fmt.Errorf("%s нет среди участников беты", login))
			}
			b := beta.Bind(master, login, id)
			f.Bound = slices.DeleteFunc(f.Bound, func(x beta.Binding) bool { return x.Login == login && x.ID == id })
			f.Bound = append(f.Bound, b)
			fmt.Printf("%-16s привязан ключ %s\n", login, id)
		}
	case "relay":
		// адрес своего сервера: шифруется для каждого участника, в репозиторий открытым не попадает
		master, err := masterKey(f)
		if err != nil {
			fail(err)
		}
		sub := ""
		if len(args) > 0 {
			sub = args[0]
		}
		switch sub {
		case "show":
			if v := f.RelayAdmin(master); v != "" {
				fmt.Println(v)
			} else {
				fmt.Println("адрес не задан")
			}
			return
		case "clear":
			f.Relay = nil
			fmt.Println("адрес своего сервера убран")
		case "set":
			// из stdin, а не аргументом: не остается в истории команд
			fmt.Fprint(os.Stderr, "адрес (zeno+wss://host:port/ws?k=ключ): ")
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			v := strings.TrimSpace(line)
			if !strings.HasPrefix(v, "zeno+") {
				fail(errors.New("адрес должен начинаться с zeno+wss://"))
			}
			if err := sealRelayAll(f, master, v); err != nil {
				fail(err)
			}
			fmt.Println("адрес зашифрован для участников:", len(f.Relay))
		default:
			fail(errors.New("relay set, relay show или relay clear"))
		}
	case "pack":
		// пак звуков: zip из *.mp3 папки, зашифрован случайным ключом; ключ - для каждого участника
		master, err := masterKey(f)
		if err != nil {
			fail(err)
		}
		switch {
		case len(args) == 1 && args[0] == "clear":
			f.Pack = nil
			if err := os.WriteFile(packPath, nil, 0o644); err != nil {
				fail(err)
			}
			fmt.Println("пак звуков убран")
		case len(args) == 2 && args[0] == "set":
			n, err := writePack(f, master, args[1])
			if err != nil {
				fail(err)
			}
			fmt.Printf("пак: файлов %d, зашифрован для участников: %d\n", n, len(f.Pack))
		default:
			fail(errors.New("pack set <папка> или pack clear"))
		}
	case "strict":
		if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
			fail(errors.New("strict on или strict off"))
		}
		f.RequireBound = args[0] == "on"
		if f.RequireBound {
			for _, u := range f.Users {
				if !slices.ContainsFunc(f.Bound, func(b beta.Binding) bool { return b.Login == u.Login }) {
					fmt.Println("внимание: у", u.Login, "нет привязанного ключа - новых друзей он добавить не сможет")
				}
			}
		}
	case "add", "passwd":
		master, err := masterKey(f)
		if err != nil {
			fail(err)
		}
		if len(args) == 0 {
			fail(errors.New("укажите логин"))
		}
		for _, login := range args {
			login = beta.NormLogin(login)
			i := slices.IndexFunc(f.Users, func(e beta.Entry) bool { return e.Login == login })
			if cmd == "add" && i >= 0 {
				fail(fmt.Errorf("%s уже есть, для нового пароля: passwd", login))
			}
			if cmd == "passwd" && i < 0 {
				fail(fmt.Errorf("%s нет в списке", login))
			}
			pw := password()
			e, err := beta.Seal(master, login, pw)
			if err != nil {
				fail(err)
			}
			if i >= 0 {
				f.Users[i] = e
			} else {
				f.Users = append(f.Users, e)
			}
			f.Revoked = slices.DeleteFunc(f.Revoked, func(s string) bool { return s == login })
			fmt.Printf("%-16s %s\n", login, pw)
		}
		if v := f.RelayAdmin(master); v != "" {
			if err := sealRelayAll(f, master, v); err != nil {
				fail(err)
			}
		}
		if k := f.PackKeyAdmin(master); k != nil {
			if err := sealPackAll(f, master, k); err != nil {
				fail(err)
			}
		}
	case "remove":
		for _, login := range args {
			login = beta.NormLogin(login)
			f.Users = slices.DeleteFunc(f.Users, func(e beta.Entry) bool { return e.Login == login })
			if !slices.Contains(f.Revoked, login) {
				f.Revoked = append(f.Revoked, login)
			}
			f.Relay = slices.DeleteFunc(f.Relay, func(r beta.RelayBox) bool { return r.Login == login })
			f.Pack = slices.DeleteFunc(f.Pack, func(r beta.RelayBox) bool { return r.Login == login })
			fmt.Println("отозван:", login)
		}
	default:
		fail(errors.New("неизвестная команда " + cmd))
	}
	if err := save(f); err != nil {
		fail(err)
	}
	fmt.Println("beta_users.json обновлен - соберите и выпустите новую версию")
}

const packPath = "soundpack.bin" // в корне проекта, вшивается в программу

// writePack собирает zip из *.mp3 папки, шифрует новым ключом в soundpack.bin
// и раздает ключ участникам.
func writePack(f *beta.File, master ed25519.PrivateKey, dir string) (int, error) {
	ents, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	n := 0
	for _, e := range ents {
		if e.IsDir() || !strings.EqualFold(filepath.Ext(e.Name()), ".mp3") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return 0, err
		}
		// mp3 уже сжат: Store, без Deflate
		w, err := zw.CreateHeader(&zip.FileHeader{Name: strings.ToLower(e.Name()), Method: zip.Store})
		if err != nil {
			return 0, err
		}
		if _, err := w.Write(b); err != nil {
			return 0, err
		}
		n++
	}
	if err := zw.Close(); err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, errors.New("в папке нет mp3")
	}
	k := beta.PackKey()
	blob, err := beta.SealPack(k, buf.Bytes())
	if err != nil {
		return 0, err
	}
	if err := sealPackAll(f, master, k); err != nil {
		return 0, err
	}
	return n, os.WriteFile(packPath, blob, 0o644)
}

// sealPackAll шифрует ключ пака заново для всех участников.
func sealPackAll(f *beta.File, master ed25519.PrivateKey, k []byte) error {
	f.Pack = nil
	for _, u := range f.Users {
		if slices.Contains(f.Revoked, u.Login) {
			continue
		}
		r, err := beta.SealPackKey(master, u.Login, k)
		if err != nil {
			return err
		}
		f.Pack = append(f.Pack, r)
	}
	return nil
}

// sealRelayAll шифрует адрес своего сервера заново для всех участников.
func sealRelayAll(f *beta.File, master ed25519.PrivateKey, v string) error {
	f.Relay = nil
	for _, u := range f.Users {
		if slices.Contains(f.Revoked, u.Login) {
			continue
		}
		r, err := beta.SealRelay(master, u.Login, v)
		if err != nil {
			return err
		}
		f.Relay = append(f.Relay, r)
	}
	return nil
}

// parseFriendCode достает логин и ключ из кода дружбы (формат как в profile.go).
func parseFriendCode(code string) (login, id string, err error) {
	const prefix = "ZENO-FRIEND:"
	code = strings.Join(strings.Fields(code), "")
	if !strings.HasPrefix(code, prefix) {
		return "", "", errors.New("это не код дружбы Zeno: " + code)
	}
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(code, prefix))
	var card struct {
		ID    string `json:"id"`
		Login string `json:"l"`
	}
	if err == nil {
		err = json.Unmarshal(b, &card)
	}
	pub, _ := base64.RawURLEncoding.DecodeString(card.ID)
	if err != nil || len(pub) != ed25519.PublicKeySize || card.Login == "" {
		return "", "", errors.New("код дружбы поврежден")
	}
	return beta.NormLogin(card.Login), card.ID, nil
}

func load() (*beta.File, error) {
	b, err := os.ReadFile(usersFile)
	if errors.Is(err, os.ErrNotExist) {
		return &beta.File{}, nil
	}
	if err != nil {
		return nil, err
	}
	return beta.Parse(b)
}

func save(f *beta.File) error {
	if f.Users == nil {
		f.Users = []beta.Entry{}
	}
	if f.Revoked == nil {
		f.Revoked = []string{}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(usersFile, append(b, '\n'), 0o644)
}

// masterKey читает закрытый ключ; при первом запуске создает его.
func masterKey(f *beta.File) (ed25519.PrivateKey, error) {
	p := keyPath()
	b, err := os.ReadFile(p)
	switch {
	case err == nil:
		seed, err := base64.RawStdEncoding.DecodeString(string(b))
		if err != nil || len(seed) != ed25519.SeedSize {
			return nil, errors.New("ключ администратора поврежден: " + p)
		}
		k := ed25519.NewKeyFromSeed(seed)
		pub := base64.RawStdEncoding.EncodeToString(k.Public().(ed25519.PublicKey))
		if f.Master != "" && f.Master != pub {
			return nil, errors.New("ключ " + p + " не от этой беты")
		}
		f.Master = pub
		return k, nil
	case errors.Is(err, os.ErrNotExist) && f.Master == "":
		pub, k, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(p, []byte(base64.RawStdEncoding.EncodeToString(k.Seed())), 0o600); err != nil {
			return nil, err
		}
		f.Master = base64.RawStdEncoding.EncodeToString(pub)
		fmt.Println("создан ключ администратора:", p, "- сделайте копию")
		return k, nil
	case errors.Is(err, os.ErrNotExist):
		return nil, errors.New("нет ключа администратора " + p + " (бета уже создана другим ключом)")
	}
	return nil, err
}

// password: 12 случайных знаков без похожих (0/O, 1/l/I), группами по 4.
func password() string {
	const abc = "abcdefghjkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	out := make([]byte, 0, 14)
	for i := range 12 {
		if i > 0 && i%4 == 0 {
			out = append(out, '-')
		}
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(abc))))
		if err != nil {
			fail(err)
		}
		out = append(out, abc[n.Int64()])
	}
	return string(out)
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "ошибка:", err)
	os.Exit(1)
}
