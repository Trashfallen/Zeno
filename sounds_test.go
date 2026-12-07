package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func testPack(t *testing.T, files ...string) *Sounds {
	t.Helper()
	dir := t.TempDir()
	s := &Sounds{dir: dir, pack: filepath.Join(dir, "pack"), cmd: make(chan []string, 16)}
	s.SetVolume(800, 800, 800)
	if err := os.MkdirAll(s.pack, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if err := os.WriteFile(filepath.Join(s.pack, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestSoundPackFiles(t *testing.T) {
	s := testPack(t, "ring-a.mp3", "Ring-B.MP3", "ring-c.wav", "outgoing-1.mp3", "connect.mp3", "notes.txt")
	if got := len(s.packFiles("ring-")); got != 2 {
		t.Fatalf("ring-: %d файлов, ждали 2", got)
	}
	if got := len(s.packFiles("outgoing-")); got != 1 {
		t.Fatalf("outgoing-: %d, ждали 1", got)
	}
	if got := len(s.packFiles("")); got != 4 {
		t.Fatalf("все mp3: %d, ждали 4", got)
	}
	if s.packFile("connect") == "" {
		t.Fatal("connect.mp3 не найден")
	}
	if s.packFile("friend-join") != "" {
		t.Fatal("friend-join.mp3 нет, а найден")
	}
}

func TestSoundNameIsSafe(t *testing.T) {
	s := testPack(t, "connect.mp3")
	for _, bad := range []string{"../connect", `..\connect`, "Connect", "c:/x", "", "a b"} {
		if s.packFile(bad) != "" {
			t.Fatalf("имя %q пропущено", bad)
		}
	}
}

func TestSoundPlayFallsBack(t *testing.T) {
	s := testPack(t, "connect.mp3", "outgoing-1.mp3")
	if !s.Play("connect") || s.Play("mic-off") {
		t.Fatal("Play: есть файл - true, нет - false")
	}
	if !s.Outgoing(true) {
		t.Fatal("Outgoing: гудки в паке есть")
	}
	empty := testPack(t)
	if empty.Outgoing(true) {
		t.Fatal("Outgoing: пустой пак - окно гудит само")
	}
}

func TestSoundVolume(t *testing.T) {
	s := testPack(t, "connect.mp3", "outgoing-1.mp3")
	s.SetVolume(-5, 2000, 0)
	if s.volRing.Load() != 0 || s.volMsg.Load() != 1000 || s.volFx.Load() != 0 {
		t.Fatalf("громкость не зажата в 0-1000: %d %d %d", s.volRing.Load(), s.volMsg.Load(), s.volFx.Load())
	}
	for len(s.cmd) > 0 {
		<-s.cmd
	}
	// звук события выключен ползунком: окно не должно играть свой, MCI молчит
	if !s.Play("connect") || len(s.cmd) != 0 {
		t.Fatal("Play при громкости 0 должен молчать и вернуть true")
	}
	if !s.Outgoing(true) || len(s.cmd) != 0 {
		t.Fatal("гудки при громкости звонка 0 должны молчать")
	}
	s.SetVolume(500, 500, 500)
	<-s.cmd
	s.Play("connect")
	if c := <-s.cmd; c[2] != "setaudio zfx volume to 500" {
		t.Fatalf("команда громкости: %q", c[2])
	}
}

// TestSoundPackMCILive: каждый файл пака открывается MCI и имеет длину.
// ZENO_SOUND_PACK=<папка пака> go test -run SoundPackMCILive -v
func TestSoundPackMCILive(t *testing.T) {
	dir := os.Getenv("ZENO_SOUND_PACK")
	if dir == "" {
		t.Skip("ZENO_SOUND_PACK не задан")
	}
	runtime.LockOSThread() // MCI держит устройства за потоком, как loop()
	defer runtime.UnlockOSThread()
	s := &Sounds{pack: dir}
	files := s.packFiles("")
	if len(files) == 0 {
		t.Fatal("в паке нет mp3")
	}
	mci := func(c string) (string, uintptr) {
		buf := make([]uint16, 256)
		p, _ := windows.UTF16PtrFromString(c)
		r, _, _ := procMciSendStringW.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
		return windows.UTF16ToString(buf), r
	}
	for i, f := range files {
		alias := "ztest" + strconv.Itoa(i)
		if _, r := mci(s.open(alias, f)); r != 0 {
			t.Errorf("%s: open -> ошибка MCI %d", filepath.Base(f), r)
			continue
		}
		mci("set " + alias + " time format milliseconds")
		ms, r := mci("status " + alias + " length")
		mci("close " + alias)
		n, _ := strconv.Atoi(ms)
		if r != 0 || n <= 0 {
			t.Errorf("%s: длина %q, ошибка %d", filepath.Base(f), ms, r)
			continue
		}
		t.Logf("%-28s %6.1f с", filepath.Base(f), float64(n)/1000)
	}
}
