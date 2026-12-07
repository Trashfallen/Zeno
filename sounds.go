package main

// Звонок и звук сообщения играет сама программа через MCI Windows, а не окно:
// встроенный браузер в свернутом или спрятанном в трей окне может молчать.
// Файлы берутся из ui/ (вшиты в exe) и один раз выкладываются в папку данных.
// MCI держит устройства за потоком, поэтому все команды идут из одного потока.
//
// Свои звуки пользователя - пак в sounds/pack (в git и exe не входят):
//   ring-*.mp3      - мелодии входящего; каждый звонок случайная из них и ring.mp3
//   outgoing-*.mp3  - гудки исходящего; случайная, по кругу
//   <событие>.mp3   - звук события (friend-join, connect, mic-off ...); нет файла -
//                     окно играет встроенный звук
//   message.mp3     - заменяет звук сообщения

import (
	"io/fs"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var procMciSendStringW = windows.NewLazySystemDLL("winmm.dll").NewProc("mciSendStringW")

// имя события из окна идет в путь файла - только буквы, цифры и дефис
var soundName = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

type Sounds struct {
	dir  string
	pack string
	cmd  chan []string
	// громкость MCI 0-1000 из настроек окна (ползунки «Звуки»)
	volRing, volMsg, volFx atomic.Int32
}

func newSounds(dir string) *Sounds {
	s := &Sounds{dir: filepath.Join(dir, "sounds"), cmd: make(chan []string, 16)}
	s.pack = filepath.Join(s.dir, "pack")
	s.SetVolume(850, 800, 800)
	_ = os.MkdirAll(s.dir, 0o755)
	for _, name := range []string{"ring.mp3", "message.mp3"} {
		if b, err := fs.ReadFile(uiFiles, "ui/"+name); err == nil {
			path := filepath.Join(s.dir, name)
			if fi, err := os.Stat(path); err != nil || fi.Size() != int64(len(b)) {
				_ = writeAtomic(path, b)
			}
		}
	}
	if n := len(s.packFiles("")); n > 0 {
		logf("Звук: пак %s, файлов %d", s.pack, n)
	}
	go s.loop()
	return s
}

func (s *Sounds) loop() {
	runtime.LockOSThread()
	for cmds := range s.cmd {
		for _, c := range cmds {
			quiet := strings.HasPrefix(c, "?") || strings.HasPrefix(c, "close")
			c = strings.TrimPrefix(c, "?")
			p, _ := windows.UTF16PtrFromString(c)
			if r, _, _ := procMciSendStringW.Call(uintptr(unsafe.Pointer(p)), 0, 0, 0); r != 0 && !quiet {
				logf("Звук: %q -> ошибка MCI %d", c, r)
			}
		}
	}
}

func (s *Sounds) open(alias, path string) string {
	return `open "` + path + `" type mpegvideo alias ` + alias
}

// packFiles - файлы пака, чье имя начинается с prefix (без учета регистра)
func (s *Sounds) packFiles(prefix string) []string {
	ents, err := os.ReadDir(s.pack)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range ents {
		n := strings.ToLower(e.Name())
		if e.IsDir() || !strings.HasSuffix(n, ".mp3") || !strings.HasPrefix(n, prefix) {
			continue
		}
		out = append(out, filepath.Join(s.pack, e.Name()))
	}
	sort.Strings(out)
	return out
}

// packFile - файл события из пака или "", если его нет
func (s *Sounds) packFile(name string) string {
	if !soundName.MatchString(name) {
		return ""
	}
	p := filepath.Join(s.pack, name+".mp3")
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return p
	}
	return ""
}

func pick(files []string) string {
	return files[rand.IntN(len(files))]
}

// Ring включает или выключает мелодию входящего звонка (по кругу).
// Мелодия случайная: встроенная ring.mp3 или любая ring-*.mp3 из пака.
func (s *Sounds) Ring(on bool) {
	if !on {
		s.cmd <- []string{"stop zring", "close zring"}
		return
	}
	v := s.volRing.Load()
	if v == 0 {
		return // звонок выключен ползунком
	}
	file := pick(append([]string{filepath.Join(s.dir, "ring.mp3")}, s.packFiles("ring-")...))
	logf("Звук: звонок %s", filepath.Base(file))
	s.cmd <- []string{"close zring", s.open("zring", file), vol("zring", v), "play zring repeat"}
}

// Outgoing - гудки исходящего из пака (outgoing-*.mp3, по кругу).
// false - в паке гудков нет, окно гудит само.
func (s *Sounds) Outgoing(on bool) bool {
	if !on {
		s.cmd <- []string{"stop zout", "close zout"}
		return true
	}
	files := s.packFiles("outgoing-")
	if len(files) == 0 {
		return false
	}
	v := s.volRing.Load()
	if v == 0 {
		return true // гудки выключены ползунком звонка
	}
	s.cmd <- []string{"close zout", s.open("zout", pick(files)), vol("zout", v), "play zout repeat"}
	return true
}

// Play - звук события из пака. false - файла нет, окно играет встроенный.
func (s *Sounds) Play(name string) bool {
	p := s.packFile(name)
	if p == "" {
		return false
	}
	v := s.volFx.Load()
	if v == 0 {
		return true // события выключены ползунком - окно тоже молчит
	}
	s.cmd <- []string{"close zfx", s.open("zfx", p), vol("zfx", v), "play zfx"}
	return true
}

// Message - короткий звук нового сообщения (первая секунда файла).
func (s *Sounds) Message() {
	v := s.volMsg.Load()
	if v == 0 {
		return
	}
	p := s.packFile("message")
	if p == "" {
		p = filepath.Join(s.dir, "message.mp3")
	}
	s.cmd <- []string{"close zmsg", s.open("zmsg", p), vol("zmsg", v), "play zmsg from 0 to 1000"}
}

// OpenPack открывает папку пака в проводнике (создает, если ее нет).
func (s *Sounds) OpenPack() error {
	if err := os.MkdirAll(s.pack, 0o755); err != nil {
		return err
	}
	cmd := exec.Command("explorer.exe")
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `explorer.exe "` + s.pack + `"`}
	if err := cmd.Start(); err != nil {
		return err
	}
	go cmd.Wait()
	return nil
}

// PackInfo - сколько файлов в паке (для настроек)
func (s *Sounds) PackInfo() M {
	return M{"dir": s.pack, "files": len(s.packFiles(""))}
}

func vol(alias string, v int32) string {
	return "setaudio " + alias + " volume to " + strconv.Itoa(int(v))
}

func clampVol(v int) int32 {
	return int32(min(max(v, 0), 1000))
}

// SetVolume - громкость звонка (входящий и гудки), сообщения и звуков событий,
// 0-1000. Играющий сейчас звонок становится тише или громче сразу.
func (s *Sounds) SetVolume(ring, msg, fx int) {
	s.volRing.Store(clampVol(ring))
	s.volMsg.Store(clampVol(msg))
	s.volFx.Store(clampVol(fx))
	if s.cmd == nil {
		return
	}
	select {
	case s.cmd <- []string{"?" + vol("zring", s.volRing.Load()), "?" + vol("zout", s.volRing.Load())}:
	default: // очередь занята - новая громкость применится со следующего звука
	}
}
