package main

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// Письмо другу не в сети через локальный relay (собирается из tools/relay):
// ZENO_MAIL_TEST=1 go test -run MailLocal -v
func TestMailLocal(t *testing.T) {
	if os.Getenv("ZENO_MAIL_TEST") == "" {
		t.Skip("ZENO_MAIL_TEST=1 для теста с локальным relay")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "relay.exe")
	if out, err := exec.Command("go", "build", "-o", bin, "./tools/relay").CombinedOutput(); err != nil {
		t.Fatalf("сборка relay: %v\n%s", err, out)
	}
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	const key = "test-key-0123456789abcdef"
	startRelay := func() *exec.Cmd {
		cmd := exec.Command(bin, "-addr", fmt.Sprintf("127.0.0.1:%d", port), "-key", key,
			"-logs", filepath.Join(dir, "logs"), "-data", dir)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(500 * time.Millisecond)
		return cmd
	}
	srv := startRelay()
	defer func() { srv.Process.Kill() }()
	url := fmt.Sprintf("zeno+ws://127.0.0.1:%d/ws?k=%s", port, key)

	testBeta(t)
	ann, bob := testAccount(t, "ann"), testAccount(t, "bob")
	if _, err := ann.AddFriend(bob.FriendCode()); err != nil {
		t.Fatal(err)
	}
	if _, err := bob.AddFriend(ann.FriendCode()); err != nil {
		t.Fatal(err)
	}
	start := func(acc *Account) *Auto {
		au := newAuto(nil)
		au.acc = acc
		au.Sync()
		ready := make(chan struct{}, 1)
		r := dialRelay(url, func(transport) { ready <- struct{}{} }, au.onMessage)
		au.mu.Lock()
		au.ts = []transport{r}
		au.mu.Unlock()
		au.attachMail()
		r.SetTopics(au.topics())
		select {
		case <-ready:
		case <-time.After(10 * time.Second):
			t.Fatal("relay не подключился")
		}
		return au
	}
	wait := func(au *Auto, kind string) autoEvent {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			for _, ev := range au.Poll(500 * time.Millisecond) {
				if ev.Kind == kind {
					return ev
				}
			}
		}
		t.Fatalf("нет события %s", kind)
		return autoEvent{}
	}

	a := start(ann)
	defer a.Stop()
	if !a.MailReady() {
		t.Fatal("MailReady = false")
	}
	msg := Message{ID: "m-1", TS: time.Now().UnixMilli(), Text: "привет, пока тебя нет"}
	if err := a.MailSend(bob.ID(), msg); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2500 * time.Millisecond) // ящик пишется на диск через 2 с после изменения

	// перезапуск сервера: письмо должно пережить его (ящик на диске)
	srv.Process.Kill()
	srv.Wait()
	// ящик сохраняется на диск через 2 с после изменения - kill был позже
	srv = startRelay()
	for i := 0; i < 100 && !a.MailReady(); i++ {
		time.Sleep(200 * time.Millisecond) // отправитель переподключается после перезапуска
	}

	b := start(bob)
	defer b.Stop()
	ev := wait(b, "mail")
	var got Message
	_ = json.Unmarshal([]byte(ev.Data), &got)
	if got.ID != "m-1" || got.Text != msg.Text || got.From != ann.ID() {
		t.Fatalf("письмо: %+v", got)
	}
	hist := bob.LoadHistory(ann.ID(), 10)
	if len(hist) != 1 || hist[0].ID != "m-1" {
		t.Fatalf("история: %+v", hist)
	}
	t.Log("письмо дошло и записано в историю")
	if ack := wait(a, "mail-ack"); ack.Data != "m-1" || ack.From != bob.ID() {
		t.Fatalf("подтверждение: %+v", ack)
	}
	t.Log("отправитель получил «доставлено»")

	// после подтверждения ящик пуст: повторное подключение письма не приносит
	b.Stop()
	time.Sleep(500 * time.Millisecond)
	b2 := start(bob)
	defer b2.Stop()
	for _, ev := range b2.Poll(2 * time.Second) {
		if ev.Kind == "mail" {
			t.Fatal("письмо пришло второй раз")
		}
	}
}
