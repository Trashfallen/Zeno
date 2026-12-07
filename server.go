package main

// Локальный HTTP-сервер для окна программы: отдает интерфейс (ui/, вшит в exe)
// и JSON API. Слушает только 127.0.0.1, все /api/* требуют токен (X-Token),
// чтобы сайты в браузере не могли управлять программой.
//
// Порт постоянный (запоминается в настройках): от адреса страницы браузер
// считает идентификаторы микрофонов и камер и разрешения, со случайным портом
// выбранное устройство забывалось бы при каждом запуске.

import (
	"crypto/rand"
	"crypto/subtle"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

//go:embed ui
var uiFiles embed.FS

const maxBody = 32 << 20 // кадр трансляции в PNG бывает несколько МБ

var errNotFound = errors.New("не найдено")

type Server struct {
	app   *App
	token string
	ln    net.Listener
	srv   *http.Server
}

func newServer(app *App) (*Server, error) {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	ln, err := listen(app.cfg)
	if err != nil {
		return nil, err
	}
	s := &Server{app: app, token: hex.EncodeToString(b), ln: ln}
	s.srv = &http.Server{Handler: s, ReadHeaderTimeout: 10 * time.Second}
	if logger != nil {
		s.srv.ErrorLog = logger // паники в обработчиках net/http ловит сам и пишет сюда
	}
	return s, nil
}

func listen(cfg *Config) (net.Listener, error) {
	if p := int(cfg.Num("port")); p > 0 {
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			return ln, nil
		}
		logf("Порт %d занят, беру другой", p)
	}
	for range 30 {
		p := 20000 + mrand.IntN(30000)
		if ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p)); err == nil {
			_ = cfg.Set(M{"port": float64(p)})
			return ln, nil
		}
	}
	return net.Listen("tcp", "127.0.0.1:0")
}

func (s *Server) Port() int   { return s.ln.Addr().(*net.TCPAddr).Port }
func (s *Server) URL() string { return "http://127.0.0.1:" + strconv.Itoa(s.Port()) + "/#t=" + s.token }
func (s *Server) Start()      { go s.srv.Serve(s.ln) }
func (s *Server) Stop()       { _ = s.srv.Close() }

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		s.api(w, r)
		return
	}
	if isYG(r.URL.Path) {
		s.ygServe(w, r)
		return
	}
	s.static(w, r)
}

func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/")
	if name == "" {
		name = "index.html"
	}
	b, err := fs.ReadFile(uiFiles, "ui/"+name)
	if err != nil || !strings.Contains(name, ".") {
		http.NotFound(w, r)
		return
	}
	ct := map[string]string{
		".html": "text/html; charset=utf-8", ".js": "text/javascript; charset=utf-8", ".mjs": "text/javascript; charset=utf-8",
		".css": "text/css; charset=utf-8", ".png": "image/png", ".svg": "image/svg+xml", ".mp3": "audio/mpeg", ".json": "application/json",
	}[name[strings.LastIndex(name, "."):]]
	if ct == "" {
		ct = "application/octet-stream"
	}
	h := w.Header()
	h.Set("Content-Type", ct)
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'self'; img-src 'self' data: blob:; media-src 'self' blob:; "+
		"style-src 'self' 'unsafe-inline'; script-src 'self' 'wasm-unsafe-eval'; connect-src 'self'")
	_, _ = w.Write(b)
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	b, err := json.Marshal(v)
	if err != nil {
		logf("JSON: %v", err)
		code, b = 500, []byte(`{"error":"внутренняя ошибка"}`)
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("X-Token")), []byte(s.token)) != 1 {
		writeJSON(w, 403, M{"error": "нет доступа"})
		return
	}
	// потоковые и двоичные ответы - мимо JSON
	switch strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/"), "/") {
	case "sysaudio/stream":
		s.sysAudioStream(w, r)
		return
	case "screen/frame":
		s.screenFrame(w, r)
		return
	case "nscreen/preview-stream":
		s.nativePreviewStream(w, r)
		return
	}
	body := M{}
	if r.Method == http.MethodPost {
		b, err := io.ReadAll(io.LimitReader(r.Body, maxBody))
		if err == nil && len(b) > 0 {
			err = json.Unmarshal(b, &body)
		}
		if err != nil {
			writeJSON(w, 400, M{"error": "кривой запрос: " + err.Error()})
			return
		}
	}
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/"), "/")
	if path == "yg/open" {
		s.ygCookieSet(w) // окно ЯГессера ходит в /yg/ с этим печеньем
	}
	res, err := s.route(path, body)
	switch {
	case errors.Is(err, errNotFound):
		writeJSON(w, 404, M{"error": "не найдено"})
	case err != nil:
		writeJSON(w, 400, M{"error": err.Error()})
	case res == nil:
		writeJSON(w, 200, M{"ok": true})
	default:
		writeJSON(w, 200, res)
	}
}

func str(m M, k string) string { v, _ := m[k].(string); return v }

func (s *Server) state() M {
	app := s.app
	st := M{"version": appVersion, "app": appName, "settings": app.cfg.All(), "autostart": autostartEnabled(),
		"update": app.updater.State(), "account": nil}
	if acc := app.profiles.Current(); acc != nil {
		st["account"] = acc.Info()
		st["friends"] = acc.Friends()
	}
	return st
}

func (s *Server) route(path string, body M) (any, error) {
	app := s.app
	switch path {
	case "state":
		return s.state(), nil
	case "login":
		acc, err := app.profiles.Login(str(body, "login"), str(body, "password"))
		if err != nil {
			return nil, err
		}
		app.auto.Start(acc)
		go app.sounds.LoadBetaPack(acc)
		_ = app.cfg.Set(M{"last_login": str(body, "login")})
		return s.state(), nil
	case "logout":
		app.auto.Stop()
		app.sounds.DropBetaPack()
		return nil, app.profiles.Logout()
	case "settings":
		if err := app.cfg.Set(body); err != nil {
			return nil, err
		}
		return app.cfg.All(), nil
	case "autostart":
		on, _ := body["on"].(bool)
		return M{"autostart": autostartEnabled()}, setAutostart(on)
	case "show":
		app.window.Show()
		return nil, nil
	case "attention":
		show, _ := body["show"].(bool)
		app.window.Attention(show)
		return nil, nil
	case "notify":
		app.notify(str(body, "title"), str(body, "text"))
		return nil, nil
	case "capturebar":
		on, _ := body["active"].(bool)
		app.SetCaptureActive(on)
		return nil, nil
	case "logs/upload":
		return nil, app.UploadLogs("manual")
	case "relay/info":
		_, _, ok := relayHTTP("/logs")
		return M{"builtin": ok}, nil
	case "screen/sources":
		return M{"sources": app.ScreenSources()}, nil
	case "screen/pick":
		return nil, app.ScreenPick(str(body, "id"))
	case "screen/picked":
		app.ScreenPicked()
		return nil, nil
	case "nscreen/start":
		return app.NativeStart(body)
	case "nscreen/answer":
		return nil, app.NativeAnswer(str(body, "sdp"))
	case "nscreen/quality":
		n := func(k string) int { v, _ := body[k].(float64); return int(v) }
		app.NativeQuality(n("w"), n("h"), n("fps"), n("kbps"), str(body, "mode") == "detail")
		return nil, nil
	case "nscreen/stats":
		return app.NativeStats(), nil
	case "nscreen/stop":
		app.NativeStop()
		return nil, nil
	case "net/stun":
		app.stun.Wait(20 * time.Second)
		return app.stun.Info(), nil
	case "ring":
		on, _ := body["on"].(bool)
		app.sounds.Ring(on)
		return nil, nil
	case "sound":
		if str(body, "name") == "message" {
			app.sounds.Message()
			return M{"played": true}, nil
		}
		return M{"played": app.sounds.Play(str(body, "name"))}, nil
	case "sound/outgoing":
		on, _ := body["on"].(bool)
		return M{"played": app.sounds.Outgoing(on)}, nil
	case "sound/volume":
		num := func(k string, def int) int {
			if f, ok := body[k].(float64); ok {
				return int(f * 10) // окно шлет проценты 0-100
			}
			return def
		}
		app.sounds.SetVolume(num("ring", 85), num("message", 80), num("events", 80))
		return nil, nil
	case "sound/pack":
		return app.sounds.PackInfo(), nil
	case "sound/pack/open":
		return nil, app.sounds.OpenPack()
	case "fullscreen":
		on, _ := body["on"].(bool)
		app.window.SetFullscreen(on)
		return nil, nil
	case "file/begin":
		return nil, app.FileBegin(str(body, "id"), str(body, "name"))
	case "file/chunk":
		return nil, app.FileChunk(str(body, "id"), str(body, "data"))
	case "file/end":
		p, err := app.FileEnd(str(body, "id"))
		if err != nil {
			return nil, err
		}
		return M{"path": p}, nil
	case "file/cancel":
		app.FileCancel(str(body, "id"))
		return nil, nil
	case "file/read":
		d, err := app.FileRead(str(body, "path"))
		if err != nil {
			return nil, err
		}
		return M{"data": d}, nil
	case "file/open":
		reveal, _ := body["reveal"].(bool)
		return nil, app.FileOpen(str(body, "path"), reveal)
	case "snapshot":
		path, err := saveSnapshot(str(body, "png"))
		if err != nil {
			return nil, err
		}
		return M{"path": path}, nil
	case "ptt":
		vk, _ := body["vk"].(float64)
		app.ptt.Set(int(vk))
		return nil, nil
	case "open-url":
		if u := str(body, "url"); strings.HasPrefix(u, "https://") {
			openURL(u)
		}
		return nil, nil
	case "update/check":
		app.updater.Check()
		return app.updater.State(), nil
	case "update/install":
		go app.installUpdate()
		return nil, nil
	case "quit":
		go app.Quit()
		return nil, nil
	case "yg/open":
		return nil, nil
	}

	acc := app.profiles.Current()
	if acc == nil {
		return nil, errors.New("сначала войдите")
	}
	switch path {
	case "profile":
		if err := acc.SetProfile(str(body, "nick"), str(body, "color")); err != nil {
			return nil, err
		}
		return s.state(), nil
	case "friendcode":
		return M{"code": acc.FriendCode()}, nil
	case "friends/add":
		fr, err := acc.AddFriend(str(body, "code"))
		if err != nil {
			return nil, err
		}
		app.auto.Sync()
		return M{"friend": fr, "friends": acc.Friends()}, nil
	case "friends/remove":
		err := acc.RemoveFriend(str(body, "id"))
		app.auto.Sync()
		return M{"friends": acc.Friends()}, err
	case "peer/state":
		logf("Соединение с %s: %s", short8(str(body, "friend")), str(body, "state"))
		return nil, nil
	case "auto/poll":
		ms, _ := body["timeout"].(float64)
		if ms <= 0 || ms > 30000 {
			ms = 25000
		}
		return M{"events": app.auto.Poll(time.Duration(ms) * time.Millisecond), "online": app.auto.Online(), "mail": app.auto.MailReady()}, nil
	case "mail/send":
		var m Message
		b, _ := json.Marshal(body["msg"])
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, errors.New("кривое сообщение")
		}
		return nil, app.auto.MailSend(str(body, "to"), m)
	case "auto/send":
		reply, _ := body["reply"].(bool)
		return nil, app.auto.Send(str(body, "to"), str(body, "kind"), str(body, "data"), reply)
	case "friends/update":
		if err := acc.UpdateFriend(str(body, "id"), str(body, "nick"), str(body, "color")); err != nil {
			return nil, err
		}
		return M{"friends": acc.Friends()}, nil
	case "invite/make":
		code, nonce, err := acc.MakeInvite(str(body, "type"), str(body, "to"), str(body, "nonce"), str(body, "sdp"))
		if err != nil {
			return nil, err
		}
		return M{"code": code, "nonce": nonce}, nil
	case "rdv/offer":
		short, n, err := app.rdv.Offer(acc, str(body, "to"), str(body, "code"))
		if err != nil {
			return nil, err
		}
		return M{"short": short, "brokers": n}, nil
	case "rdv/wait":
		ms, _ := body["timeout"].(float64)
		if ms <= 0 || ms > 30000 {
			ms = 25000
		}
		code, ok := app.rdv.Wait(str(body, "short"), time.Duration(ms)*time.Millisecond)
		return M{"code": code, "ok": ok}, nil
	case "rdv/fetch":
		code, from, err := app.rdv.Fetch(acc, str(body, "short"))
		if err != nil {
			return nil, err
		}
		return M{"code": code, "friend": from}, nil
	case "rdv/answer":
		return nil, app.rdv.Answer(acc, str(body, "short"), str(body, "code"))
	case "rdv/cancel":
		app.rdv.Close(str(body, "short"))
		return nil, nil
	case "invite/open":
		in, fr, err := acc.OpenInvite(str(body, "code"))
		if err != nil {
			return nil, err
		}
		return M{"type": in.T, "nonce": in.N, "sdp": in.SDP, "friend": fr}, nil
	case "history":
		limit, _ := body["limit"].(float64)
		if limit <= 0 {
			limit = 300
		}
		return M{"messages": acc.LoadHistory(str(body, "friend"), int(limit))}, nil
	case "history/add":
		var m Message
		b, _ := json.Marshal(body["msg"])
		if err := json.Unmarshal(b, &m); err != nil || m.ID == "" {
			return nil, errors.New("кривое сообщение")
		}
		return nil, acc.AppendHistory(str(body, "friend"), m)
	}
	if strings.HasPrefix(path, "lan/") {
		return app.lanRoute(path, body)
	}
	if strings.HasPrefix(path, "bt/") {
		return app.btRoute(path, body)
	}
	return nil, errNotFound
}
