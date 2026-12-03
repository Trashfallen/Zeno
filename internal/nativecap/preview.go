package nativecap

// Превью своей трансляции у себя: те же кадры H.264, что уходят другу,
// отдаются своей странице напрямую (локальный API), а она декодирует их
// видеокартой (WebCodecs). Полное разрешение и частота, как видит друг, почти
// без нагрузки на процессор и без сетевого соединения: второе соединение
// WebRTC к своей же странице у пользователя не поднималось (брандмауэр, VPN-
// адаптеры), и оставались снимки экрана 5 к/с.

import (
	"sync"
	"time"
)

type previewSub struct {
	ch       chan Frame
	needKey  bool // кадр пропал (страница не успевала) - ждем ключевой
	lastAskK time.Time
}

type localPreview struct {
	mu   sync.Mutex
	subs map[*previewSub]bool
}

// PreviewSubscribe - кадры для превью; cancel отписывает. Сразу просит
// ключевой кадр, чтобы картинка появилась без ожидания.
func (s *Sender) PreviewSubscribe() (<-chan Frame, func()) {
	sub := &previewSub{ch: make(chan Frame, 8), needKey: true}
	s.preview.mu.Lock()
	if s.preview.subs == nil {
		s.preview.subs = map[*previewSub]bool{}
	}
	s.preview.subs[sub] = true
	s.preview.mu.Unlock()
	s.stream.KeyFrame()
	var once sync.Once
	return sub.ch, func() {
		once.Do(func() {
			s.preview.mu.Lock()
			if s.preview.subs[sub] {
				delete(s.preview.subs, sub)
				close(sub.ch)
			}
			s.preview.mu.Unlock()
		})
	}
}

// previewFrame раздает кадр подписчикам, не задерживая отправку другу
func (s *Sender) previewFrame(f Frame) {
	s.preview.mu.Lock()
	defer s.preview.mu.Unlock()
	for sub := range s.preview.subs {
		if sub.needKey && !f.Key {
			// без ключевого кадра декодер не начнет - попросим, но не чаще раза в 2 с
			if time.Since(sub.lastAskK) > 2*time.Second {
				sub.lastAskK = time.Now()
				go s.stream.KeyFrame()
			}
			continue
		}
		select {
		case sub.ch <- f:
			sub.needKey = false
		default:
			sub.needKey = true
		}
	}
}

func (s *Sender) closePreview() {
	s.preview.mu.Lock()
	for sub := range s.preview.subs {
		close(sub.ch)
	}
	s.preview.subs = nil
	s.preview.mu.Unlock()
}
