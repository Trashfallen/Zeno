package main

// Сообщения другу, который сейчас не в сети: письмо шифруется ключом пары
// (как и сигналы автосоединения) и кладется в почтовый ящик получателя на
// своем сервере (tools/relay). Получатель при подключении забирает ящик,
// пишет сообщение в историю, подтверждает (сервер удаляет письмо) и шлет
// отправителю «доставлено» по каналу пары. Сервер видит только случайное имя
// ящика и шифротекст; хранит до 7 дней. Без своего сервера (нет в бете или не
// вошли) отправка недоступна - как раньше, только при соединении.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// mailBox - ящик, в который пишут адресату recipient в паре p
func mailBox(p *autoPair, recipient string) string {
	h := sha256.Sum256([]byte("zeno-mailbox|" + p.topic + "|" + recipient))
	return p.topic + "/m/" + hex.EncodeToString(h[:8])
}

func (au *Auto) relays() []*relayT {
	au.mu.Lock()
	defer au.mu.Unlock()
	var out []*relayT
	for _, t := range au.ts {
		if r, ok := t.(*relayT); ok {
			out = append(out, r)
		}
	}
	return out
}

// MailReady - можно ли сейчас оставить письмо (свой сервер на связи)
func (au *Auto) MailReady() bool {
	for _, r := range au.relays() {
		if r.Ready() {
			return true
		}
	}
	return false
}

// attachMail подключает прием писем к своему серверу и подписывает свои ящики
func (au *Auto) attachMail() {
	au.mu.Lock()
	acc := au.acc
	var boxes []string
	if acc != nil {
		for _, p := range au.pairs {
			boxes = append(boxes, mailBox(p, acc.ID()))
		}
	}
	au.mu.Unlock()
	for _, r := range au.relays() {
		r.onMail = au.onMail
		r.SetMailBoxes(boxes)
	}
}

// MailSend оставляет сообщение в ящике друга.
func (au *Auto) MailSend(to string, m Message) error {
	au.mu.Lock()
	p := au.byID[to]
	acc := au.acc
	au.mu.Unlock()
	if p == nil || acc == nil {
		return errNotFound
	}
	if m.ID == "" || len(m.ID) > 64 || m.Text == "" {
		return errors.New("кривое сообщение")
	}
	m.From = acc.ID()
	m.File = nil // файлы - только при соединении
	data, _ := json.Marshal(m)
	w := autoWire{ID: m.ID, TS: m.TS, autoEvent: autoEvent{From: acc.ID(), Kind: "mail", Data: string(data)}}
	plain, _ := json.Marshal(w)
	box := mailBox(p, to)
	nonce := make([]byte, p.aead.NonceSize())
	_, _ = rand.Read(nonce)
	payload := p.aead.Seal(nonce, nonce, plain, []byte(box))
	for _, r := range au.relays() {
		if r.Ready() {
			if err := r.MailPut(box, m.ID, payload); err != nil {
				return err
			}
			logf("Почта: письмо -> %s", short8(to))
			return nil
		}
	}
	return errors.New("свой сервер сейчас недоступен - сообщение уйдет, когда вы соединитесь")
}

func (au *Auto) onMail(box, id string, data []byte) {
	au.mu.Lock()
	acc := au.acc
	var p *autoPair
	if acc != nil {
		for _, x := range au.pairs {
			if mailBox(x, acc.ID()) == box {
				p = x
				break
			}
		}
	}
	au.mu.Unlock()
	if p == nil || len(data) < p.aead.NonceSize() {
		return
	}
	ack := func() {
		for _, r := range au.relays() {
			r.MailAck(box, id)
		}
	}
	plain, err := p.aead.Open(nil, data[:p.aead.NonceSize()], data[p.aead.NonceSize():], []byte(box))
	if err != nil {
		ack() // мусор в ящике - убираем
		return
	}
	var w autoWire
	var m Message
	if json.Unmarshal(plain, &w) != nil || w.From != p.friend || w.Kind != "mail" ||
		json.Unmarshal([]byte(w.Data), &m) != nil || m.ID != id {
		ack()
		return
	}
	m.From = p.friend
	m.File = nil
	if now := time.Now().UnixMilli(); m.TS > now || m.TS <= 0 {
		m.TS = now
	}
	// сначала в историю, потом подтверждение: письмо не пропадет при сбое
	if err := acc.AppendHistory(p.friend, m); err != nil {
		logf("Почта: не записалось в историю: %v", err)
		return
	}
	ack()
	logf("Почта: письмо <- %s", short8(p.friend))
	b, _ := json.Marshal(m)
	au.push(autoEvent{From: p.friend, Kind: "mail", Data: string(b), TS: m.TS})
	go func() { _ = au.Send(p.friend, "mail-ack", m.ID, false) }()
}
