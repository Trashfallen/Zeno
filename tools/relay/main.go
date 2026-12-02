// relay - свой сервер сигналов для Zeno и прием журналов от тестеров.
//
// Сигналы: WebSocket /ws, темы как у MQTT. Сервер только пересылает
// сообщения - они уже зашифрованы ключом пары (X25519), содержимого он не
// видит. Последнее сообщение темы с флагом retain хранится 24 ч (для коротких
// кодов). Журналы: POST /logs, тело - gzip, складываются в папку.
//
// Нагрузка минимальная: килобайты в сутки на пару, память - десятки МБ.
// Слушает только локальный адрес, наружу - через nginx с TLS (X-Real-IP).
//
// Запуск: relay -addr 127.0.0.1:PORT -key KEY -logs /var/lib/zeno-relay/logs
// (ключ можно в ZENO_RELAY_KEY). Адрес сервера и ключ в репозиторий не кладутся.
package main

import (
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	maxFrame      = 64 << 10
	maxTopics     = 256
	maxTopicLen   = 200
	maxConnsPerIP = 20
	maxRetained   = 20000
	retainTTL     = 24 * time.Hour
	msgRate       = 20 // сообщений в секунду на соединение (запас - 200)
	msgBurst      = 200
	maxLogBody    = 8 << 20
	logsPerHour   = 30 // журналов в час с одного адреса
	logsDirCap    = 500 << 20
)

var (
	addr    = flag.String("addr", "127.0.0.1:8790", "адрес для nginx")
	keyFlag = flag.String("key", "", "общий ключ клиентов (или ZENO_RELAY_KEY)")
	logsDir = flag.String("logs", "/var/lib/zeno-relay/logs", "куда класть журналы")
	key     string
)

func main() {
	flag.Parse()
	key = *keyFlag
	if key == "" {
		key = os.Getenv("ZENO_RELAY_KEY")
	}
	if len(key) < 16 {
		log.Fatal("нужен ключ не короче 16 знаков: -key или ZENO_RELAY_KEY")
	}
	if err := os.MkdirAll(*logsDir, 0o750); err != nil {
		log.Fatal(err)
	}
	h := newHub()
	go h.sweep()
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", h.serveWS)
	mux.HandleFunc("/logs", serveLogs)
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	srv := &http.Server{Addr: *addr, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Printf("relay слушает %s", *addr)
	log.Fatal(srv.ListenAndServe())
}

func authorized(r *http.Request) bool {
	k := r.Header.Get("X-Zeno-Key")
	if k == "" {
		k = r.URL.Query().Get("k")
	}
	return subtle.ConstantTimeCompare([]byte(k), []byte(key)) == 1
}

func clientIP(r *http.Request) string {
	if ip := r.Header.Get("X-Real-IP"); ip != "" {
		return ip
	}
	host := r.RemoteAddr
	if i := strings.LastIndex(host, ":"); i > 0 {
		host = host[:i]
	}
	return host
}

// ---------- сигналы ----------

type retained struct {
	data []byte
	at   time.Time
}

type hub struct {
	mu       sync.Mutex
	subs     map[string]map[*client]bool
	retained map[string]retained
	perIP    map[string]int
}

func newHub() *hub {
	return &hub{subs: map[string]map[*client]bool{}, retained: map[string]retained{}, perIP: map[string]int{}}
}

type client struct {
	conn   *websocket.Conn
	send   chan []byte
	topics map[string]bool
	tokens float64
	last   time.Time
}

// кадры: клиент -> сервер {"op":"sub","topics":[...]} | {"op":"pub","t":..,"d":..,"r":bool} | {"op":"clear","t":..}
// сервер -> клиент {"t":..,"d":..}; d - base64 (json []byte)
type frame struct {
	Op     string   `json:"op,omitempty"`
	Topics []string `json:"topics,omitempty"`
	T      string   `json:"t,omitempty"`
	D      []byte   `json:"d,omitempty"`
	R      bool     `json:"r,omitempty"`
}

var upgrader = websocket.Upgrader{ReadBufferSize: 4096, WriteBufferSize: 4096, CheckOrigin: func(*http.Request) bool { return true }}

func (h *hub) serveWS(w http.ResponseWriter, r *http.Request) {
	if !authorized(r) {
		http.NotFound(w, r) // без ключа сервер выглядит как пустой
		return
	}
	ip := clientIP(r)
	h.mu.Lock()
	if h.perIP[ip] >= maxConnsPerIP {
		h.mu.Unlock()
		http.Error(w, "слишком много соединений", http.StatusTooManyRequests)
		return
	}
	h.perIP[ip]++
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		if h.perIP[ip]--; h.perIP[ip] <= 0 {
			delete(h.perIP, ip)
		}
		h.mu.Unlock()
	}()
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	c := &client{conn: conn, send: make(chan []byte, 64), topics: map[string]bool{}, tokens: msgBurst, last: time.Now()}
	defer h.drop(c)
	go c.writer()
	conn.SetReadLimit(maxFrame)
	_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(90 * time.Second)) })
	for {
		_, b, err := conn.ReadMessage()
		if err != nil {
			return
		}
		_ = conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		if !c.allow() {
			continue // слишком часто - лишнее молча теряем
		}
		var f frame
		if json.Unmarshal(b, &f) != nil {
			continue
		}
		switch f.Op {
		case "sub":
			h.subscribe(c, f.Topics)
		case "pub":
			if validTopic(f.T) {
				h.publish(f.T, f.D, f.R)
			}
		case "clear":
			if validTopic(f.T) {
				h.mu.Lock()
				delete(h.retained, f.T)
				h.mu.Unlock()
			}
		}
	}
}

func validTopic(t string) bool { return t != "" && len(t) <= maxTopicLen }

// allow - ведро токенов на соединение
func (c *client) allow() bool {
	now := time.Now()
	c.tokens = min(msgBurst, c.tokens+now.Sub(c.last).Seconds()*msgRate)
	c.last = now
	if c.tokens < 1 {
		return false
	}
	c.tokens--
	return true
}

func (c *client) writer() {
	ping := time.NewTicker(30 * time.Second)
	defer ping.Stop()
	for {
		select {
		case b, ok := <-c.send:
			if !ok {
				_ = c.conn.Close()
				return
			}
			_ = c.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if c.conn.WriteMessage(websocket.TextMessage, b) != nil {
				_ = c.conn.Close()
				return
			}
		case <-ping.C:
			if c.conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)) != nil {
				_ = c.conn.Close()
				return
			}
		}
	}
}

func (h *hub) subscribe(c *client, topics []string) {
	want := map[string]bool{}
	for _, t := range topics {
		if validTopic(t) && len(want) < maxTopics {
			want[t] = true
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for t := range c.topics {
		if !want[t] {
			delete(h.subs[t], c)
			if len(h.subs[t]) == 0 {
				delete(h.subs, t)
			}
		}
	}
	for t := range want {
		if c.topics[t] {
			continue
		}
		if h.subs[t] == nil {
			h.subs[t] = map[*client]bool{}
		}
		h.subs[t][c] = true
		if m, ok := h.retained[t]; ok && time.Since(m.at) < retainTTL {
			c.push(t, m.data)
		}
	}
	c.topics = want
}

func (h *hub) publish(t string, d []byte, retain bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if retain {
		if len(d) == 0 {
			delete(h.retained, t)
		} else if _, ok := h.retained[t]; ok || len(h.retained) < maxRetained {
			h.retained[t] = retained{data: d, at: time.Now()}
		}
	}
	if len(d) == 0 {
		return
	}
	for c := range h.subs[t] {
		c.push(t, d)
	}
}

// push - под h.mu; медленный клиент теряет сообщение, а не держит сервер
func (c *client) push(t string, d []byte) {
	b, _ := json.Marshal(frame{T: t, D: d})
	select {
	case c.send <- b:
	default:
	}
}

func (h *hub) drop(c *client) {
	h.mu.Lock()
	for t := range c.topics {
		delete(h.subs[t], c)
		if len(h.subs[t]) == 0 {
			delete(h.subs, t)
		}
	}
	c.topics = nil
	close(c.send)
	h.mu.Unlock()
}

func (h *hub) sweep() {
	for range time.Tick(10 * time.Minute) {
		h.mu.Lock()
		for t, m := range h.retained {
			if time.Since(m.at) > retainTTL {
				delete(h.retained, t)
			}
		}
		n := len(h.retained)
		conns := 0
		for _, v := range h.perIP {
			conns += v
		}
		h.mu.Unlock()
		log.Printf("соединений %d, тем с сохраненным сообщением %d", conns, n)
	}
}

// ---------- журналы ----------

var (
	logMu    sync.Mutex
	logTimes = map[string][]time.Time{}
	unsafeRe = regexp.MustCompile(`[^\p{L}\p{N}._-]+`)
)

func clean(s string, n int) string {
	s = unsafeRe.ReplaceAllString(s, "_")
	if r := []rune(s); len(r) > n {
		s = string(r[:n])
	}
	if s == "" {
		s = "unknown"
	}
	return s
}

func serveLogs(w http.ResponseWriter, r *http.Request) {
	if !authorized(r) || r.Method != http.MethodPost {
		http.NotFound(w, r) // без ключа сервер выглядит как пустой
		return
	}
	ip := clientIP(r)
	logMu.Lock()
	var recent []time.Time
	for _, t := range logTimes[ip] {
		if time.Since(t) < time.Hour {
			recent = append(recent, t)
		}
	}
	if len(recent) >= logsPerHour {
		logMu.Unlock()
		http.Error(w, "слишком часто", http.StatusTooManyRequests)
		return
	}
	logTimes[ip] = append(recent, time.Now())
	logMu.Unlock()

	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxLogBody))
	if err != nil || len(body) < 2 || body[0] != 0x1f || body[1] != 0x8b {
		http.Error(w, "нужен gzip до 8 МБ", http.StatusBadRequest)
		return
	}
	q := r.URL.Query()
	name := fmt.Sprintf("%s-%s-%s-%s.log.gz", time.Now().Format("20060102-150405"),
		clean(q.Get("who"), 32), clean(q.Get("ver"), 16), clean(q.Get("kind"), 10))
	if err := os.WriteFile(filepath.Join(*logsDir, name), body, 0o640); err != nil {
		http.Error(w, "не сохранилось", http.StatusInternalServerError)
		return
	}
	log.Printf("журнал %s (%d КБ) от %s", name, len(body)>>10, ip)
	pruneLogs()
	_, _ = io.WriteString(w, "ok")
}

// pruneLogs держит папку журналов не больше logsDirCap: старые удаляются
func pruneLogs() {
	files, _ := filepath.Glob(filepath.Join(*logsDir, "*.log.gz"))
	sort.Strings(files) // имя начинается с даты
	var total int64
	sizes := make([]int64, len(files))
	for i, f := range files {
		if st, err := os.Stat(f); err == nil {
			sizes[i] = st.Size()
			total += st.Size()
		}
	}
	for i := 0; total > logsDirCap && i < len(files); i++ {
		if os.Remove(files[i]) == nil {
			total -= sizes[i]
		}
	}
}
