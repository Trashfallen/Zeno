package main

import (
	"os"
	"testing"
	"time"
)

// Живой тест своего сервера: ZENO_RELAY_TEST=zeno+wss://...?k=... go test -run RelayLive
// Адрес только из переменной - в репозиторий не попадает.
func TestRelayLive(t *testing.T) {
	raw := os.Getenv("ZENO_RELAY_TEST")
	if raw == "" {
		t.Skip("ZENO_RELAY_TEST не задан")
	}
	got := make(chan string, 4)
	ready := make(chan struct{}, 2)
	onReady := func(transport) { ready <- struct{}{} }
	a := dialRelay(raw, onReady, func(topic string, b []byte) { got <- "a:" + topic + ":" + string(b) })
	b := dialRelay(raw, onReady, func(topic string, b []byte) { got <- "b:" + topic + ":" + string(b) })
	defer a.Close()
	defer b.Close()
	for i := 0; i < 2; i++ {
		select {
		case <-ready:
		case <-time.After(15 * time.Second):
			t.Fatal("нет подключения к своему серверу")
		}
	}
	b.SetTopics([]string{"zeno-test/t1"})
	time.Sleep(300 * time.Millisecond)
	t0 := time.Now()
	if err := a.Publish("zeno-test/t1", []byte("hello"), false); err != nil {
		t.Fatal(err)
	}
	select {
	case m := <-got:
		if m != "b:zeno-test/t1:hello" {
			t.Fatalf("пришло %q", m)
		}
		t.Logf("доставлено за %v", time.Since(t0))
	case <-time.After(5 * time.Second):
		t.Fatal("сообщение не дошло")
	}
	// retained: новый подписчик получает сохраненное
	_ = a.Publish("zeno-test/r1", []byte("kept"), true)
	time.Sleep(300 * time.Millisecond)
	b.SetTopics([]string{"zeno-test/t1", "zeno-test/r1"})
	select {
	case m := <-got:
		if m != "b:zeno-test/r1:kept" {
			t.Fatalf("retained: %q", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("сохраненное сообщение не пришло")
	}
	a.Clear("zeno-test/r1")
}

// без ключа сервер не пускает
func TestRelayLiveNoKey(t *testing.T) {
	raw := os.Getenv("ZENO_RELAY_TEST")
	if raw == "" {
		t.Skip("ZENO_RELAY_TEST не задан")
	}
	r := dialRelay(raw[:len(raw)-4]+"XXXX", nil, func(string, []byte) {})
	defer r.Close()
	time.Sleep(4 * time.Second)
	if r.Ready() {
		t.Fatal("сервер пустил с неверным ключом")
	}
}
