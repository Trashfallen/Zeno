package main

import (
	"io/fs"
	"os"
	"sync/atomic"
	"testing"
	"time"
)

func TestPCMSource(t *testing.T) {
	data, err := fs.ReadFile(uiFiles, "ui/message.mp3")
	if err != nil {
		t.Fatal(err)
	}
	src, rate, err := newPCMSource(data, false, 500)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, rate*4) // секунда
	if n := src.fill(buf); n != rate*4/2 {
		t.Fatalf("предел 500 мс: %d байт, ждали %d", n, rate*4/2)
	}
	// по кругу: звук не кончается
	src, _, _ = newPCMSource(data, true, 0)
	for range 5 {
		if n := src.fill(buf); n != len(buf) {
			t.Fatalf("по кругу оборвалось: %d", n)
		}
	}
	b := []byte{0x00, 0x40, 0x00, 0xC0} // 16384, -16384
	scale(b, 500)
	if b[0] != 0x00 || b[1] != 0x20 || b[2] != 0x00 || b[3] != 0xE0 {
		t.Fatalf("громкость 50%%: %x", b)
	}
}

// живой звук из памяти: ZENO_SOUND_LIVE=1 (нужно звуковое устройство)
func TestPlayMemLive(t *testing.T) {
	if os.Getenv("ZENO_SOUND_LIVE") == "" {
		t.Skip("ZENO_SOUND_LIVE не задан")
	}
	data, _ := fs.ReadFile(uiFiles, "ui/ring.mp3")
	var v atomic.Int32
	v.Store(300)
	p, err := playMem(data, true, 0, &v)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	start := time.Now()
	p.Stop()
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("остановка заняла %v", d)
	}
	msg, _ := fs.ReadFile(uiFiles, "ui/message.mp3")
	p, err = playMem(msg, false, 1000, &v)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		t.Fatal("звук на секунду не закончился сам")
	}
}
