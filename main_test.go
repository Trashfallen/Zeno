package main

import (
	"strconv"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"zeno/internal/beta"
)

func TestNewerVersion(t *testing.T) {
	cases := []struct {
		tag, cur string
		want     bool
	}{
		{"v0.1.1", "0.1.0", true},
		{"v1.0", "0.9.9", true},
		{"0.2.0", "0.1.10", true},
		{"v0.1.0", "0.1.0", false},
		{"v0.0.9", "0.1.0", false},
		{"garbage", "0.1.0", false},
		{"v0.2.0", "dev", false},
	}
	for _, c := range cases {
		if got := newerVersion(c.tag, c.cur); got != c.want {
			t.Errorf("newerVersion(%q, %q) = %v", c.tag, c.cur, got)
		}
	}
}

// testBeta подменяет список беты на временный с двумя участниками.
func testBeta(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, master, _ := ed25519.GenerateKey(rand.Reader)
	f := &beta.File{Master: base64.RawStdEncoding.EncodeToString(master.Public().(ed25519.PublicKey))}
	for _, l := range []string{"ann", "bob"} {
		e, err := beta.Seal(master, l, "pw-"+l)
		if err != nil {
			t.Fatal(err)
		}
		f.Users = append(f.Users, e)
	}
	old := betaUsers
	betaUsers = f
	t.Cleanup(func() { betaUsers = old })
	return master
}

func TestBetaBoundCert(t *testing.T) {
	master := testBeta(t)
	ann, bob, carl := testAccount(t, "ann"), testAccount(t, "bob"), testAccount(t, "bob")
	// "mallory": логин и сертификат v1 из чужого кода дружбы, свой ключ
	mallory := testAccount(t, "ann")
	// пока строгая проверка выключена, все как раньше
	if _, err := bob.AddFriend(mallory.FriendCode()); err != nil {
		t.Fatalf("v1 без строгой проверки: %v", err)
	}
	betaUsers.Bound = []beta.Binding{beta.Bind(master, "ann", ann.ID()), beta.Bind(master, "bob", bob.ID())}
	betaUsers.RequireBound = true
	if betaUsers.BoundCert("ann", ann.ID()) == nil || betaUsers.BoundCert("ann", mallory.ID()) != nil {
		t.Fatal("нет сертификата v2 для привязанного ключа")
	}
	if _, err := bob.AddFriend(ann.FriendCode()); err != nil {
		t.Fatalf("привязанный ключ не принят: %v", err)
	}
	if _, err := carl.AddFriend(mallory.FriendCode()); err == nil {
		t.Fatal("чужой ключ под логином ann принят при строгой проверке")
	}
	// уже добавленный друг со старым кодом не ломается
	if _, err := bob.AddFriend(mallory.FriendCode()); err != nil {
		t.Fatalf("известный друг с v1: %v", err)
	}
	// сертификат v2 не переносится на другой ключ
	var card friendCard
	b, _ := b64.DecodeString(strings.TrimPrefix(ann.FriendCode(), friendPrefix))
	json.Unmarshal(b, &card)
	card.ID = mallory.ID()
	b, _ = json.Marshal(card)
	if _, err := carl.AddFriend(friendPrefix + b64.EncodeToString(b)); err == nil {
		t.Fatal("сертификат v2 принят с подмененным ключом")
	}
	betaUsers.Revoked = []string{"ann"}
	if _, err := carl.AddFriend(ann.FriendCode()); err == nil {
		t.Fatal("отозванный логин принят по v2")
	}
}

func testAccount(t *testing.T, login string) *Account {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	_, _ = rand.Read(seed)
	cert, err := betaUsers.Login(login, "pw-"+login)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	f := accountFile{V: 1, Login: login, Nick: strings.ToUpper(login), Cert: b64.EncodeToString(cert), Friends: []Friend{}}
	return newAccount(dir, filepath.Join(dir, "account.json"), f, seed)
}

func TestBetaLogin(t *testing.T) {
	testBeta(t)
	if _, err := betaUsers.Login("ANN ", "pw-ann"); err != nil {
		t.Fatalf("верный пароль не принят: %v", err)
	}
	if _, err := betaUsers.Login("ann", "pw-bob"); err == nil {
		t.Fatal("чужой пароль принят")
	}
	if _, err := betaUsers.Login("nobody", "x"); err == nil {
		t.Fatal("неизвестный логин принят")
	}
	betaUsers.Revoked = []string{"bob"}
	if _, err := betaUsers.Login("bob", "pw-bob"); err != beta.ErrRevoked {
		t.Fatalf("отозванный логин: %v", err)
	}
}

func TestFriendsAndInvites(t *testing.T) {
	testBeta(t)
	ann, bob := testAccount(t, "ann"), testAccount(t, "bob")
	if _, err := ann.AddFriend(ann.FriendCode()); err == nil {
		t.Fatal("свой код принят")
	}
	if _, err := ann.AddFriend(bob.FriendCode()); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.AddFriend(ann.FriendCode()); err != nil {
		t.Fatal(err)
	}
	sdp := "v=0\r\no=- 1 2 IN IP4 127.0.0.1\r\ns=-\r\nt=0 0\r\na=fingerprint:sha-256 AA:BB\r\n"
	code, nonce, err := ann.MakeInvite("offer", bob.ID(), "", sdp)
	if err != nil {
		t.Fatal(err)
	}
	in, from, err := bob.OpenInvite(code)
	if err != nil {
		t.Fatal(err)
	}
	if in.SDP != sdp || in.N != nonce || from.ID != ann.ID() || in.T != "offer" {
		t.Fatalf("код разобран неверно: %+v", in)
	}
	if _, _, err := ann.OpenInvite(code); err == nil {
		t.Fatal("код, сделанный для Боба, открылся у Анны")
	}
	// подмена SDP ломает подпись
	in.SDP = strings.Replace(in.SDP, "AA:BB", "CC:DD", 1)
	if ed25519.Verify(ed25519.PublicKey(mustB64(t, ann.ID())), in.signed(), mustB64(t, in.Sig)) {
		t.Fatal("подпись приняла подмененный SDP")
	}
	if _, _, err := bob.OpenInvite(code[:len(code)-10]); err == nil {
		t.Fatal("обрезанный код принят")
	}
}

func mustB64(t *testing.T, s string) []byte {
	b, err := b64.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestHistory(t *testing.T) {
	testBeta(t)
	ann := testAccount(t, "ann")
	for i, text := range []string{"привет", "как дела", "привет"} {
		m := Message{ID: string(rune('a' + i)), From: ann.ID(), TS: time.Now().UnixMilli(), Text: text}
		if err := ann.AppendHistory("friend", m); err != nil {
			t.Fatal(err)
		}
	}
	_ = ann.AppendHistory("friend", Message{ID: "a", Text: "повтор"})
	got := ann.LoadHistory("friend", 10)
	if len(got) != 3 || got[1].Text != "как дела" {
		t.Fatalf("история: %+v", got)
	}
	if len(ann.LoadHistory("other", 10)) != 0 {
		t.Fatal("чужая история не пустая")
	}
	if got := ann.LoadHistory("friend", 2); len(got) != 2 || got[0].Text != "как дела" {
		t.Fatalf("limit: %+v", got)
	}
}

func TestEmbeddedBetaUsers(t *testing.T) {
	f, err := beta.Parse(betaUsersJSON)
	if err != nil {
		t.Fatal(err)
	}
	if f.Master == "" || len(f.Users) == 0 {
		t.Fatal("в beta_users.json нет участников")
	}
	if strings.Contains(string(betaUsersJSON), "password") {
		t.Fatal("в beta_users.json что-то похожее на пароль")
	}
}

func TestShortCodes(t *testing.T) {
	cases := map[string]string{"k7q-2m9": "K7Q2M9", " K7Q2M9 ": "K7Q2M9", "K7Q2M": "", "K7Q2M9X": "", "K7Q*M9": "", "AB0CD1": ""}
	for in, want := range cases {
		if got := normShort(in); got != want {
			t.Errorf("normShort(%q) = %q, want %q", in, got, want)
		}
	}
	for range 100 {
		if s := newShort(); normShort(s) != s {
			t.Fatalf("новый код %q не проходит проверку", s)
		}
	}
}

func TestRendezvousCrypto(t *testing.T) {
	testBeta(t)
	ann, bob := testAccount(t, "ann"), testAccount(t, "bob")
	if _, err := ann.AddFriend(bob.FriendCode()); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.AddFriend(ann.FriendCode()); err != nil {
		t.Fatal(err)
	}
	s1, _ := ann.sharedSecret(bob.ID())
	s2, _ := bob.sharedSecret(ann.ID())
	if len(s1) != 32 || string(s1) != string(s2) {
		t.Fatal("общий секрет у друзей разный")
	}
	short := newShort()
	topic := rdvTopic(short)
	box, err := ann.rdvSeal(bob.ID(), short, topic, "ZENO:длинный-код")
	if err != nil {
		t.Fatal(err)
	}
	text, from, ok := bob.rdvOpen(short, topic, box)
	if !ok || text != "ZENO:длинный-код" || from != ann.ID() {
		t.Fatalf("ящик не открылся: %q %v", text, ok)
	}
	if _, _, ok := bob.rdvOpen(newShort(), topic, box); ok {
		t.Fatal("ящик открылся чужим кодом")
	}
	carl := testAccount(t, "ann") // другой ключ, тот же логин
	_, _ = carl.AddFriend(ann.FriendCode())
	if _, _, ok := carl.rdvOpen(short, topic, box); ok {
		t.Fatal("ящик открылся не тому, кому адресован")
	}
}

// ZENO_NET_TEST=1 go test -run RendezvousLive - настоящие публичные брокеры.
func TestRendezvousLive(t *testing.T) {
	if os.Getenv("ZENO_NET_TEST") == "" {
		t.Skip("нужна сеть: ZENO_NET_TEST=1")
	}
	testBeta(t)
	ann, bob := testAccount(t, "ann"), testAccount(t, "bob")
	_, _ = ann.AddFriend(bob.FriendCode())
	_, _ = bob.AddFriend(ann.FriendCode())
	app := &App{cfg: loadConfig(filepath.Join(t.TempDir(), "s.json")), quitCh: make(chan struct{})}
	r, r2 := newRendezvous(app), newRendezvous(app) // у каждого друга своя программа
	start := time.Now()
	short, n, err := r.Offer(ann, bob.ID(), "ZENO:offer")
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("код %s, брокеров %d, %v", short, n, time.Since(start))
	start = time.Now()
	code, from, err := r2.Fetch(bob, strings.ToLower(short[:3]+"-"+short[3:]))
	if err != nil || code != "ZENO:offer" || from != ann.ID() {
		t.Fatalf("fetch: %q %v", code, err)
	}
	t.Logf("получен за %v", time.Since(start))
	if err := r2.Answer(bob, short, "ZENO:answer"); err != nil {
		t.Fatal(err)
	}
	if got, ok := r.Wait(short, 10*time.Second); !ok || got != "ZENO:answer" {
		t.Fatalf("ответ не дошел: %q", got)
	}
	r.Close(short)
	r2.Close(short)
}

func TestUpdateRedirectLive(t *testing.T) {
	if os.Getenv("ZENO_NET_TEST") == "" {
		t.Skip("нужна сеть: ZENO_NET_TEST=1")
	}
	u := newUpdater()
	u.checkByRedirect("403")
	st := u.State()
	if st.Error != "" || !strings.HasPrefix(st.Version, "v") || !strings.Contains(u.asset, "/releases/download/") {
		t.Fatalf("проверка без API: %+v %s", st, u.asset)
	}
	t.Logf("последняя %s, файл %s", st.Version, u.asset)
}

func TestStunLive(t *testing.T) {
	if os.Getenv("ZENO_NET_TEST") == "" {
		t.Skip("нужна сеть: ZENO_NET_TEST=1")
	}
	p := &StunPicker{}
	p.refresh()
	info := p.Info()
	t.Logf("%+v", info)
	if len(info.Servers) == 0 || info.Direct == "" {
		t.Fatal("ни один STUN не ответил")
	}
}

// длинная история с маленьким limit: хвост верный, повтор старого ID не попадает,
// хотя сам старый ID из хвоста уже выброшен
func TestHistoryLongTail(t *testing.T) {
	testBeta(t)
	ann := testAccount(t, "ann")
	for i := 0; i < 50; i++ {
		m := Message{ID: "m" + strconv.Itoa(i), Text: "t" + strconv.Itoa(i)}
		if err := ann.AppendHistory("friend", m); err != nil {
			t.Fatal(err)
		}
	}
	_ = ann.AppendHistory("friend", Message{ID: "m1", Text: "повтор"})
	got := ann.LoadHistory("friend", 3)
	if len(got) != 3 || got[0].Text != "t47" || got[2].Text != "t49" {
		t.Fatalf("хвост: %+v", got)
	}
}
