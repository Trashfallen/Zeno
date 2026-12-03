package nativecap

// Превью своей трансляции у себя: тот же поток H.264, что уходит другу,
// вторым соединением в свою же страницу (тот же track - pion раздает пакеты
// всем подключенным). Браузер декодирует его видеокартой: полное разрешение и
// частота, как видит друг, почти без нагрузки на процессор. Раньше превью было
// снимками экрана 5 к/с.

import (
	"errors"
	"sync"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

type localPreview struct {
	mu sync.Mutex
	pc *webrtc.PeerConnection
}

// LocalOffer создает соединение для превью и возвращает предложение SDP.
// Прошлое превью (например, страница перезагрузилась) закрывается.
func (s *Sender) LocalOffer() (string, error) {
	if s == nil || s.track == nil {
		return "", errors.New("свой захват не запущен")
	}
	m := &webrtc.MediaEngine{}
	if err := registerH264(m); err != nil {
		return "", err
	}
	ir := &interceptor.Registry{}
	if err := webrtc.RegisterDefaultInterceptors(m, ir); err != nil {
		return "", err
	}
	se := webrtc.SettingEngine{}
	se.SetNetworkTypes([]webrtc.NetworkType{webrtc.NetworkTypeUDP4})
	api := webrtc.NewAPI(webrtc.WithMediaEngine(m), webrtc.WithInterceptorRegistry(ir), webrtc.WithSettingEngine(se))
	pc, err := api.NewPeerConnection(webrtc.Configuration{}) // только адреса этого ПК, без STUN
	if err != nil {
		return "", err
	}
	rs, err := pc.AddTrack(s.track)
	if err != nil {
		pc.Close()
		return "", err
	}
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		if st == webrtc.PeerConnectionStateConnected {
			s.stream.KeyFrame() // превью начинается с ключевого кадра, без ожидания следующего
		}
	})
	go func() {
		var last time.Time
		for {
			pkts, _, err := rs.ReadRTCP()
			if err != nil {
				return
			}
			for _, p := range pkts {
				switch p.(type) {
				case *rtcp.PictureLossIndication, *rtcp.FullIntraRequest:
					// превью не должно часто дергать ключевые кадры у друга
					if time.Since(last) > 2*time.Second {
						last = time.Now()
						s.stream.KeyFrame()
					}
				}
			}
		}
	}()
	offer, err := pc.CreateOffer(nil)
	if err != nil {
		pc.Close()
		return "", err
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(offer); err != nil {
		pc.Close()
		return "", err
	}
	select {
	case <-gathered:
	case <-time.After(3 * time.Second):
	}
	s.preview.mu.Lock()
	old := s.preview.pc
	s.preview.pc = pc
	s.preview.mu.Unlock()
	if old != nil {
		_ = old.Close()
	}
	return pc.LocalDescription().SDP, nil
}

// LocalAnswer принимает ответ своей страницы.
func (s *Sender) LocalAnswer(sdp string) error {
	s.preview.mu.Lock()
	pc := s.preview.pc
	s.preview.mu.Unlock()
	if pc == nil {
		return errors.New("превью не запущено")
	}
	return pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: sdp})
}

func (s *Sender) closePreview() {
	s.preview.mu.Lock()
	pc := s.preview.pc
	s.preview.pc = nil
	s.preview.mu.Unlock()
	if pc != nil {
		_ = pc.Close()
	}
}
