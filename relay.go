package main

// Свой сервер сигналов (tools/relay): WebSocket, темы как у MQTT. Идет
// первым в списке серверов, публичные брокеры остаются запасным путем.
// Сообщения пары уже зашифрованы, сервер содержимого не видит.
//
// Адрес сервера с ключом доступа лежит в beta_users.json зашифрованным для
// каждого участника (beta.RelayBox) и открывается его сертификатом, который
// дает только вход по паролю. До входа Zeno адреса не знает и к серверу не
// стучится; в репозитории и в exe - только шифротекст. Адрес задается утилитой
// администратора: go run ./tools/beta relay set.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

const relayScheme = "zeno+" // zeno+wss://host:port/ws?k=ключ

// relayAccount - текущая учетная запись (задает main); nil - не вошли
var relayAccount func() *Account

// builtinRelay - адрес своего сервера для вошедшего участника ("" - не вошли или не задан)
func builtinRelay() string {
	if relayAccount == nil {
		return ""
	}
	acc := relayAccount()
	if acc == nil {
		return ""
	}
	acc.mu.Lock()
	login, certS := acc.f.Login, acc.f.Cert
	acc.mu.Unlock()
	cert, err := b64.DecodeString(certS)
	if err != nil {
		return ""
	}
	if s := betaUsers.OpenRelay(login, cert); strings.HasPrefix(s, relayScheme) {
		return s
	}
	return ""
}

// relayHTTP - адрес HTTP-ручки того же сервера (path заменяется) и ключ
func relayHTTP(path string) (string, string, bool) {
	raw := builtinRelay()
	if raw == "" {
		return "", "", false
	}
	u, err := url.Parse(strings.TrimPrefix(raw, relayScheme))
	if err != nil {
		return "", "", false
	}
	k := u.Query().Get("k")
	u.Scheme = map[string]string{"wss": "https", "ws": "http"}[u.Scheme]
	u.Path = path
	u.RawQuery = ""
	return u.String(), k, u.Scheme != ""
}

// hideRelay убирает адрес своего сервера из текста ошибки: ошибки сети
// содержат URL и IP, а они попадают в журнал и на экран.
func hideRelay(err error) error { return hideRelayWith(builtinRelay(), err) }

func hideRelayWith(raw string, err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if raw == "" {
		return err
	}
	u, perr := url.Parse(strings.TrimPrefix(raw, relayScheme))
	if perr != nil {
		return errors.New("ошибка сети")
	}
	for _, s := range []string{u.String(), u.Host, u.Hostname(), u.Port(), u.Query().Get("k")} {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "<свой сервер>")
		}
	}
	return errors.New(msg)
}

// ---------- транспорт ----------

type relayT struct {
	url, key, name string
	onReady        func(transport)
	onMsg          func(string, []byte)

	onMail func(box, id string, data []byte) // письмо из почтового ящика

	mu     sync.Mutex
	conn   *websocket.Conn
	topics []string
	boxes  []string // свои почтовые ящики: забираем при каждом подключении
	ready  atomic.Bool
	wmu    sync.Mutex
	stop   chan struct{}
	once   sync.Once
}

type relayFrame struct {
	Op     string   `json:"op,omitempty"`
	Topics []string `json:"topics,omitempty"`
	T      string   `json:"t,omitempty"`
	D      []byte   `json:"d,omitempty"`
	R      bool     `json:"r,omitempty"`
	M      string   `json:"m,omitempty"`   // id письма
	IDs    []string `json:"ids,omitempty"` // подтвержденные письма
}

func dialRelay(raw string, onReady func(transport), onMsg func(string, []byte)) *relayT {
	r := &relayT{onReady: onReady, onMsg: onMsg, stop: make(chan struct{}), name: "свой сервер"}
	u, err := url.Parse(strings.TrimPrefix(raw, relayScheme))
	if err == nil {
		r.key = u.Query().Get("k")
		q := u.Query()
		q.Del("k")
		u.RawQuery = q.Encode()
		r.url = u.String()
		if raw != builtinRelay() {
			r.name = u.Host // свой адрес из настроек показываем как есть
		}
	}
	go r.loop()
	return r
}

func (r *relayT) Name() string { return r.name }
func (r *relayT) Ready() bool  { return r.ready.Load() }

func (r *relayT) loop() {
	wait := 2 * time.Second
	for {
		select {
		case <-r.stop:
			return
		default:
		}
		start := time.Now()
		if err := r.session(); err != nil && !errors.Is(err, errRelayClosed) {
			logf("%s: %v", r.name, hideRelay(err))
		}
		if time.Since(start) > time.Minute {
			wait = 2 * time.Second // соединение жило долго - переподключаемся сразу
		}
		select {
		case <-r.stop:
			return
		case <-time.After(wait):
		}
		wait = min(wait*2, 2*time.Minute)
	}
}

var errRelayClosed = errors.New("закрыт")

func (r *relayT) session() error {
	if r.url == "" {
		<-r.stop
		return errRelayClosed
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	d := websocket.Dialer{HandshakeTimeout: 10 * time.Second, Proxy: http.ProxyFromEnvironment}
	conn, resp, err := d.DialContext(ctx, r.url, http.Header{"X-Zeno-Key": {r.key}})
	cancel()
	if err != nil {
		if resp != nil {
			return fmt.Errorf("подключение: %v (HTTP %d)", err, resp.StatusCode)
		}
		return fmt.Errorf("подключение: %v", err)
	}
	r.mu.Lock()
	r.conn = conn
	topics := append([]string(nil), r.topics...)
	boxes := append([]string(nil), r.boxes...)
	r.mu.Unlock()
	defer func() {
		r.ready.Store(false)
		r.mu.Lock()
		r.conn = nil
		r.mu.Unlock()
		conn.Close()
	}()
	conn.SetReadLimit(64 << 10)
	_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	conn.SetPingHandler(func(s string) error {
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		r.wmu.Lock()
		defer r.wmu.Unlock()
		return conn.WriteControl(websocket.PongMessage, []byte(s), time.Now().Add(10*time.Second))
	})
	if err := r.write(conn, relayFrame{Op: "sub", Topics: topics}); err != nil {
		return err
	}
	for _, b := range boxes {
		if err := r.write(conn, relayFrame{Op: "fetch", T: b}); err != nil {
			return err
		}
	}
	r.ready.Store(true)
	if r.onReady != nil {
		go r.onReady(r)
	}
	closed := make(chan struct{})
	defer close(closed)
	go func() {
		select {
		case <-r.stop:
			conn.Close()
		case <-closed:
		}
	}()
	for {
		_, b, err := conn.ReadMessage()
		if err != nil {
			select {
			case <-r.stop:
				return errRelayClosed
			default:
			}
			return fmt.Errorf("связь прервалась: %v", err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		var f relayFrame
		if json.Unmarshal(b, &f) != nil || f.T == "" || len(f.D) == 0 {
			continue
		}
		if f.M != "" {
			if r.onMail != nil {
				r.onMail(f.T, f.M, f.D)
			}
			continue
		}
		r.onMsg(f.T, f.D)
	}
}

func (r *relayT) write(conn *websocket.Conn, f relayFrame) error {
	b, _ := json.Marshal(f)
	r.wmu.Lock()
	defer r.wmu.Unlock()
	_ = conn.SetWriteDeadline(time.Now().Add(6 * time.Second))
	return conn.WriteMessage(websocket.TextMessage, b)
}

func (r *relayT) send(f relayFrame) error {
	r.mu.Lock()
	conn := r.conn
	r.mu.Unlock()
	if conn == nil || !r.Ready() {
		return fmt.Errorf("%s: нет связи", r.name)
	}
	return r.write(conn, f)
}

func (r *relayT) SetTopics(topics []string) {
	r.mu.Lock()
	r.topics = append([]string(nil), topics...)
	r.mu.Unlock()
	_ = r.send(relayFrame{Op: "sub", Topics: topics}) // нет связи - подпишемся при подключении
}

func (r *relayT) Publish(topic string, payload []byte, retain bool) error {
	return r.send(relayFrame{Op: "pub", T: topic, D: payload, R: retain})
}

func (r *relayT) Clear(topic string) { _ = r.send(relayFrame{Op: "clear", T: topic}) }

// ---------- почтовый ящик (сообщения другу не в сети) ----------

// SetMailBoxes - свои ящики: забираются сейчас и при каждом переподключении,
// новые письма в них сервер присылает сразу.
func (r *relayT) SetMailBoxes(boxes []string) {
	r.mu.Lock()
	old := map[string]bool{}
	for _, b := range r.boxes {
		old[b] = true
	}
	r.boxes = append([]string(nil), boxes...)
	r.mu.Unlock()
	for _, b := range boxes {
		if !old[b] {
			_ = r.send(relayFrame{Op: "fetch", T: b})
		}
	}
}

func (r *relayT) MailPut(box, id string, data []byte) error {
	return r.send(relayFrame{Op: "put", T: box, M: id, D: data})
}

func (r *relayT) MailAck(box string, ids ...string) {
	_ = r.send(relayFrame{Op: "ack", T: box, IDs: ids})
}

func (r *relayT) Close() { r.once.Do(func() { close(r.stop) }) }

// ---------- журналы на свой сервер ----------

var logUploadMu sync.Mutex

// UploadLogs отправляет журнал (хвост zeno.log и последние журналы падений)
// на свой сервер. kind - crash (сам после падения) или manual (кнопка).
func (a *App) UploadLogs(kind string) error {
	endpoint, key, ok := relayHTTP("/logs")
	if !ok {
		return errors.New("в этой сборке нет своего сервера")
	}
	logUploadMu.Lock()
	defer logUploadMu.Unlock()
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	fmt.Fprintf(zw, "Zeno %s, журнал отправлен %s (%s)\n\n", appVersion, time.Now().Format("02.01.2006 15:04:05"), kind)
	crashes, _ := filepath.Glob(filepath.Join(a.paths.Logs, "crash-*.log"))
	sort.Strings(crashes)
	if len(crashes) > 2 {
		crashes = crashes[len(crashes)-2:]
	}
	for _, f := range append(crashes, filepath.Join(a.paths.Logs, "zeno.log")) {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		if len(b) > 6<<20 {
			b = b[len(b)-6<<20:]
		}
		fmt.Fprintf(zw, "===== %s (%d КБ) =====\n", filepath.Base(f), len(b)>>10)
		_, _ = zw.Write(b)
		_, _ = zw.Write([]byte("\n"))
	}
	if err := zw.Close(); err != nil {
		return err
	}
	who := "unknown"
	if acc := a.profiles.Current(); acc != nil {
		if n, _ := acc.Info()["login"].(string); n != "" {
			who = n
		}
	}
	q := url.Values{"who": {who}, "ver": {appVersion}, "kind": {kind}}
	req, err := http.NewRequest(http.MethodPost, endpoint+"?"+q.Encode(), &buf)
	if err != nil {
		return err
	}
	req.Header.Set("X-Zeno-Key", key)
	req.Header.Set("Content-Type", "application/gzip")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	resp, err := http.DefaultClient.Do(req.WithContext(ctx))
	if err != nil {
		return fmt.Errorf("свой сервер не ответил: %v", hideRelay(err))
	}
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("свой сервер: HTTP %d", resp.StatusCode)
	}
	logf("Журнал отправлен на свой сервер (%s)", kind)
	return nil
}
