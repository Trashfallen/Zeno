package main

// Почтовый ящик: сообщения другу, который сейчас не в сети. Клиент кладет
// зашифрованное сообщение в ящик получателя (put), получатель при подключении
// забирает (fetch) и подтверждает (ack) - тогда оно удаляется. Сервер видит
// только случайное имя ящика и шифротекст. Хранится 7 дней, переживает
// перезапуск (файл в папке состояния), ночную перезагрузку сервера тоже.
//
// Счетчики для отчета (/stats, только с самого сервера): соединения,
// сообщения, письма, журналы, отказы без ключа.

import (
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	mailTTL        = 7 * 24 * time.Hour
	mailPerBox     = 300
	mailMaxItem    = 32 << 10
	mailMaxTotal   = 64 << 20
	mailSaveDelay  = 2 * time.Second
	maxMailWatches = 64
)

type mailItem struct {
	ID string `json:"id"`
	D  []byte `json:"d"`
	At int64  `json:"at"`
}

type mailStore struct {
	mu    sync.Mutex
	boxes map[string][]mailItem
	total int
	path  string
	dirty chan struct{}
}

var mail = &mailStore{boxes: map[string][]mailItem{}, dirty: make(chan struct{}, 1)}

func (m *mailStore) load(dir string) {
	m.path = filepath.Join(dir, "mail.json")
	b, err := os.ReadFile(m.path)
	if err == nil {
		_ = json.Unmarshal(b, &m.boxes)
	}
	m.mu.Lock()
	m.expireLocked()
	m.mu.Unlock()
	go m.saver()
}

func (m *mailStore) expireLocked() {
	m.total = 0
	cut := time.Now().Add(-mailTTL).Unix()
	for t, items := range m.boxes {
		keep := items[:0]
		for _, it := range items {
			if it.At >= cut {
				keep = append(keep, it)
				m.total += len(it.D)
			}
		}
		if len(keep) == 0 {
			delete(m.boxes, t)
		} else {
			m.boxes[t] = keep
		}
	}
}

func (m *mailStore) changed() {
	select {
	case m.dirty <- struct{}{}:
	default:
	}
}

func (m *mailStore) saver() {
	for range m.dirty {
		time.Sleep(mailSaveDelay) // пачку изменений пишем одним файлом
		m.saveNow()
	}
}

// saveNow пишет ящики на диск сразу (и при остановке службы)
func (m *mailStore) saveNow() {
	if m.path == "" {
		return
	}
	m.mu.Lock()
	b, err := json.Marshal(m.boxes)
	m.mu.Unlock()
	if err == nil {
		tmp := m.path + ".tmp"
		if os.WriteFile(tmp, b, 0o600) == nil {
			_ = os.Rename(tmp, m.path)
		}
	}
}

// put кладет письмо; повтор с тем же id не дублируется
func (m *mailStore) put(t, id string, d []byte) bool {
	if id == "" || len(id) > 64 || len(d) == 0 || len(d) > mailMaxItem {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	box := m.boxes[t]
	for _, it := range box {
		if it.ID == id {
			return true
		}
	}
	if len(box) >= mailPerBox || m.total+len(d) > mailMaxTotal {
		return false
	}
	m.boxes[t] = append(box, mailItem{ID: id, D: d, At: time.Now().Unix()})
	m.total += len(d)
	m.changed()
	return true
}

func (m *mailStore) list(t string) []mailItem {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]mailItem(nil), m.boxes[t]...)
}

func (m *mailStore) ack(t string, ids []string) {
	if len(ids) == 0 {
		return
	}
	drop := map[string]bool{}
	for _, id := range ids {
		drop[id] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	box := m.boxes[t]
	keep := box[:0]
	for _, it := range box {
		if drop[it.ID] {
			m.total -= len(it.D)
			stats.mailDelivered.Add(1)
		} else {
			keep = append(keep, it)
		}
	}
	if len(keep) == 0 {
		delete(m.boxes, t)
	} else {
		m.boxes[t] = keep
	}
	m.changed()
}

func (m *mailStore) count() (boxes, items int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, b := range m.boxes {
		items += len(b)
	}
	return len(m.boxes), items
}

// ---------- счетчики ----------

var stats struct {
	conns, connsPeak                   atomic.Int64
	msgs, mailPut, mailDelivered, logs atomic.Int64
	denied, limited                    atomic.Int64
	since                              atomic.Int64
}

func connOpened() {
	n := stats.conns.Add(1)
	for {
		p := stats.connsPeak.Load()
		if n <= p || stats.connsPeak.CompareAndSwap(p, n) {
			return
		}
	}
}

// serveStats - только для отчета на самом сервере (nginx /stats наружу не отдает).
// ?reset=1 обнуляет суточные счетчики.
func serveStats(w http.ResponseWriter, r *http.Request) {
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() || r.Header.Get("X-Real-IP") != "" {
		http.NotFound(w, r)
		return
	}
	boxes, items := mail.count()
	out := map[string]any{
		"since": stats.since.Load(), "conns": stats.conns.Load(), "conns_peak": stats.connsPeak.Load(),
		"msgs": stats.msgs.Load(), "mail_put": stats.mailPut.Load(), "mail_delivered": stats.mailDelivered.Load(),
		"mail_waiting": items, "mail_boxes": boxes, "logs": stats.logs.Load(),
		"denied": stats.denied.Load(), "limited": stats.limited.Load(),
	}
	if r.URL.Query().Get("reset") == "1" {
		for _, c := range []*atomic.Int64{&stats.msgs, &stats.mailPut, &stats.mailDelivered, &stats.logs, &stats.denied, &stats.limited} {
			c.Store(0)
		}
		stats.connsPeak.Store(stats.conns.Load())
		stats.since.Store(time.Now().Unix())
		saveStats()
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(out)
}

// ---------- счетчики на диске ----------
// Сервер перезагружается каждую ночь: без файла утренний отчет видел только
// время после перезагрузки (с 04:00), и сутки общения выглядели нулями.

type savedStats struct {
	Since                                          int64
	Peak, Msgs, MailPut, MailDelivered, Logs, Deny int64
	Limited                                        int64
}

func statsPath() string { return filepath.Join(*dataDir, "stats.json") }

func loadStats() {
	stats.since.Store(time.Now().Unix())
	b, err := os.ReadFile(statsPath())
	if err != nil {
		return
	}
	var s savedStats
	if json.Unmarshal(b, &s) != nil {
		return
	}
	if s.Since > 0 {
		stats.since.Store(s.Since)
	}
	stats.connsPeak.Store(s.Peak)
	stats.msgs.Store(s.Msgs)
	stats.mailPut.Store(s.MailPut)
	stats.mailDelivered.Store(s.MailDelivered)
	stats.logs.Store(s.Logs)
	stats.denied.Store(s.Deny)
	stats.limited.Store(s.Limited)
}

func saveStats() {
	s := savedStats{Since: stats.since.Load(), Peak: stats.connsPeak.Load(), Msgs: stats.msgs.Load(),
		MailPut: stats.mailPut.Load(), MailDelivered: stats.mailDelivered.Load(), Logs: stats.logs.Load(),
		Deny: stats.denied.Load(), Limited: stats.limited.Load()}
	b, _ := json.Marshal(s)
	tmp := statsPath() + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, statsPath())
	}
}

// statsSaver пишет счетчики раз в минуту и при остановке службы (SIGTERM)
func statsSaver() {
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, os.Interrupt)
	t := time.NewTicker(time.Minute)
	for {
		select {
		case <-t.C:
			saveStats()
		case <-sig:
			saveStats()
			mail.saveNow()
			os.Exit(0)
		}
	}
}
