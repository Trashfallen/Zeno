package main

// Свое окно выбора трансляции (см. internal/screenpick): список окон и экранов
// с превью и проход родного диалога Chromium вместо пользователя.

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"
	"unsafe"

	"zeno/internal/nativecap"
	"zeno/internal/screenpick"
	"zeno/internal/sysaudio"
)

type screenPicker struct {
	mu   sync.Mutex
	done chan struct{}
}

var theScreenPicker screenPicker

func init() {
	// шаги повторяются каждые 40 мс, пока диалога нет - пишем только смену шага
	var mu sync.Mutex
	last := ""
	trace := os.Getenv("ZENO_PICK_TRACE") != ""
	screenpick.Debug = func(f string, a ...any) {
		if trace {
			logf("Выбор экрана [%s]: %s", time.Now().Format("05.000"), fmt.Sprintf(f, a...))
			return
		}
		mu.Lock()
		defer mu.Unlock()
		if s := fmt.Sprintf(f, a...); s != last {
			last = s
			logf("Выбор экрана: %s", s)
		}
	}
	nativecap.Logf = logf
}

// ScreenSources - окна и экраны с превью для окна выбора.
func (a *App) ScreenSources() []screenpick.Source {
	return screenpick.List(true)
}

// ScreenPick готовит проход родного диалога: окно накрыто снимком, можно звать
// getDisplayMedia. Ответ страницы - ScreenPicked.
func (a *App) ScreenPick(id string) error {
	src, ok := screenpick.Find(id)
	if !ok {
		return errors.New("источник пропал, откройте список заново")
	}
	host := a.window.hwnd()
	if host == 0 {
		return errors.New("окно программы закрыто")
	}
	p := &theScreenPicker
	p.mu.Lock()
	if p.done != nil {
		close(p.done)
	}
	done := make(chan struct{})
	p.done = done
	p.mu.Unlock()

	ready := make(chan struct{})
	go func() {
		if err := screenpick.Pick(host, src, done, func() { close(ready) }); err != nil {
			logf("Выбор экрана %q: %v", src.Name, err)
		}
	}()
	select {
	case <-ready:
	case <-time.After(2 * time.Second):
	}
	return nil
}

// ---------- свой захват (видеокарта) ----------

var (
	nativeMu sync.Mutex
	native   *nativecap.Sender
)

type iceServer struct {
	URLs       any    `json:"urls"`
	Username   string `json:"username"`
	Credential string `json:"credential"`
}

type iceEntry struct {
	URLs                 []string
	Username, Credential string
}

// parseICE - список STUN/TURN из страницы (urls - строка или массив).
func parseICE(v any) []iceEntry {
	var out []iceEntry
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var list []iceServer
	_ = json.Unmarshal(b, &list)
	for _, s := range list {
		var urls []string
		switch u := s.URLs.(type) {
		case string:
			urls = []string{u}
		case []any:
			for _, x := range u {
				if v, ok := x.(string); ok {
					urls = append(urls, v)
				}
			}
		}
		out = append(out, iceEntry{URLs: urls, Username: s.Username, Credential: s.Credential})
	}
	return out
}

// NativeStart запускает свой захват источника id и возвращает предложение SDP
// для браузера друга.
func (a *App) NativeStart(body M) (any, error) {
	src, ok := screenpick.Find(str(body, "id"))
	if !ok {
		return nil, errors.New("источник пропал, откройте список заново")
	}
	num := func(k string) int { v, _ := body[k].(float64); return int(v) }
	o := nativecap.Options{W: num("w"), H: num("h"), FPS: num("fps"), Kbps: num("kbps"), Cursor: true, Detail: str(body, "mode") == "detail"}
	hwnd, x, y := src.Target()
	if hwnd != 0 {
		o.Window = hwnd
	} else {
		o.Monitor = nativecap.MonitorAt(x, y)
	}
	var ice []nativecap.ICEServer
	for _, x := range parseICE(body["ice"]) {
		ice = append(ice, nativecap.ICEServer{URLs: x.URLs, Username: x.Username, Credential: x.Credential})
	}
	a.NativeStop()
	snd, sdp, err := nativecap.NewSender(o, ice)
	if err != nil {
		logf("Свой захват %q: %v", src.Name, err)
		return nil, err
	}
	st := snd.Stats()
	logf("Свой захват %q: %s, %dx%d, %d к/с, %d кбит/с, режим %s", src.Name, st.Encoder, st.W, st.H, o.FPS, o.Kbps, map[bool]string{true: "четкость", false: "плавность"}[o.Detail])
	nativeMu.Lock()
	native = snd
	nativeMu.Unlock()
	return M{"sdp": sdp}, nil
}

func nativeSender() *nativecap.Sender {
	nativeMu.Lock()
	defer nativeMu.Unlock()
	return native
}

func (a *App) NativeAnswer(sdp string) error {
	s := nativeSender()
	if s == nil {
		return errors.New("свой захват не запущен")
	}
	return s.SetAnswer(sdp)
}

// NativeQuality - смена качества во время своего захвата: размер, частота,
// битрейт и режим (detail - «Четкость»).
func (a *App) NativeQuality(w, h, fps, kbps int, detail bool) {
	if s := nativeSender(); s != nil {
		s.SetQuality(w, h, fps, kbps, detail)
	}
}

func (a *App) NativeStats() any {
	s := nativeSender()
	if s == nil {
		return M{"active": false}
	}
	st := s.Stats()
	ended := false
	select {
	case <-s.Done():
		ended = true
	default:
	}
	reason, gone := s.EndReason()
	return M{"active": true, "ended": ended, "reason": reason, "gone": gone, "stats": st}
}

func (a *App) NativeStop() {
	nativeMu.Lock()
	s := native
	native = nil
	nativeMu.Unlock()
	if s != nil {
		s.Stop()
	}
}

// ScreenPicked: getDisplayMedia в странице завершился - снимок можно убирать.
func (a *App) ScreenPicked() {
	p := &theScreenPicker
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.done != nil {
		close(p.done)
		p.done = nil
	}
}

// ---------- трансляция без браузерного захвата ----------
// При своем захвате картинку другу шлет nativecap. Звук системы (без звука
// Zeno) и превью у себя страница берет здесь, поэтому getDisplayMedia и
// родной диалог браузера не нужны.

// sysAudioStream отдает звук системы потоком: float32, 2 канала, 48 кГц,
// кадры подряд. Захват идет, пока страница держит запрос.
func (s *Server) sysAudioStream(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		writeJSON(w, 500, M{"error": "поток не поддерживается"})
		return
	}
	// ?window=<id источника>: только звук процессов этого окна
	var o sysaudio.Options
	what := "все, кроме Zeno"
	if id := r.URL.Query().Get("window"); id != "" {
		if src, ok := screenpick.Find(id); ok {
			if o.PID = src.ProcessID(); o.PID != 0 {
				what = fmt.Sprintf("только окно %q (процесс %d)", src.Name, o.PID)
			}
		}
	}
	ch := make(chan []float32, 64)
	put := func(b []float32) {
		select {
		case ch <- b:
		default: // страница не успевает - кусок теряем, задержка не копится
		}
	}
	var stop func()
	var err error
	if o.PID != 0 {
		stop, err = sysaudio.Start(o, put)
	} else {
		// не «все, кроме Zeno» одним захватом: на устройствах с пространственным
		// звуком (THX у Razer) Windows его не соблюдает и голос друга уходил в
		// трансляцию; программы со звуком берутся по одной и сводятся
		last := -1
		stop, err = sysaudio.StartAllExcept(uint32(os.Getpid()), put, func(n int) {
			if n != last {
				last = n
				logf("Звук системы: программ со звуком %d", n)
			}
		})
	}
	if err != nil {
		logf("Звук системы: %v", err)
		writeJSON(w, 500, M{"error": err.Error()})
		return
	}
	defer stop()
	logf("Звук системы: захват начат, %s", what)
	defer logf("Звук системы: захват остановлен")
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	fl.Flush()
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			if _, err := w.Write(unsafe.Slice((*byte)(unsafe.Pointer(&b[0])), len(b)*4)); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

// screenFrame - JPEG-снимок источника для превью (?id=...&w=ширина).
func (s *Server) screenFrame(w http.ResponseWriter, r *http.Request) {
	mw, _ := strconv.Atoi(r.URL.Query().Get("w"))
	b, err := screenpick.Frame(r.URL.Query().Get("id"), mw)
	if err != nil {
		writeJSON(w, 404, M{"error": err.Error()})
		return
	}
	h := w.Header()
	h.Set("Content-Type", "image/jpeg")
	h.Set("Cache-Control", "no-store")
	_, _ = w.Write(b)
}

// nativePreviewStream - кадры своего захвата для превью в своей странице:
// [длина u32][1 - ключевой u8][время кадра, мкс u64][Annex B]... (little-endian).
// Страница декодирует их WebCodecs. Идет, пока страница держит запрос.
func (s *Server) nativePreviewStream(w http.ResponseWriter, r *http.Request) {
	snd := nativeSender()
	fl, ok := w.(http.Flusher)
	if snd == nil || !ok {
		writeJSON(w, 404, M{"error": "свой захват не запущен"})
		return
	}
	ch, cancel := snd.PreviewSubscribe()
	defer cancel()
	logf("Свой захват: превью у себя подключено")
	defer logf("Свой захват: превью у себя отключено")
	h := w.Header()
	h.Set("Content-Type", "application/octet-stream")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(200)
	fl.Flush()
	head := make([]byte, 13)
	for {
		select {
		case <-r.Context().Done():
			return
		case f, ok := <-ch:
			if !ok {
				return // захват остановлен
			}
			binary.LittleEndian.PutUint32(head[0:], uint32(len(f.Data)))
			head[4] = 0
			if f.Key {
				head[4] = 1
			}
			binary.LittleEndian.PutUint64(head[5:], uint64(f.TS/time.Microsecond))
			if _, err := w.Write(head); err != nil {
				return
			}
			if _, err := w.Write(f.Data); err != nil {
				return
			}
			fl.Flush()
		}
	}
}
