package main

// Пак беты играет из памяти: на диске mp3 нет, есть только зашифрованный
// soundpack.bin внутри exe. MCI умеет только файлы, поэтому здесь mp3
// декодирует go-mp3, а PCM идет прямо в waveOut (winmm) - устройство по
// умолчанию, как у MCI. Громкость - тот же ползунок 0-1000, меняется на лету.

import (
	"bytes"
	"errors"
	"io"
	"runtime"
	"strconv"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/hajimehoshi/go-mp3"
	"golang.org/x/sys/windows"
)

var (
	winmm                    = windows.NewLazySystemDLL("winmm.dll")
	procWaveOutOpen          = winmm.NewProc("waveOutOpen")
	procWaveOutClose         = winmm.NewProc("waveOutClose")
	procWaveOutPrepareHeader = winmm.NewProc("waveOutPrepareHeader")
	procWaveOutUnprepare     = winmm.NewProc("waveOutUnprepareHeader")
	procWaveOutWrite         = winmm.NewProc("waveOutWrite")
	procWaveOutReset         = winmm.NewProc("waveOutReset")
)

const (
	waveMapper = 0xFFFFFFFF
	whdrDone   = 0x1
	memBufs    = 4
	memBufMs   = 100
)

type waveFormatEx struct {
	FormatTag      uint16
	Channels       uint16
	SamplesPerSec  uint32
	AvgBytesPerSec uint32
	BlockAlign     uint16
	BitsPerSample  uint16
	CbSize         uint16
}

type waveHdr struct {
	Data          *byte
	BufferLength  uint32
	BytesRecorded uint32
	User          uintptr
	Flags         uint32
	Loops         uint32
	Next          uintptr
	Reserved      uintptr
}

// memPlayer - один звук из памяти; Stop обрывает его и ждет закрытия устройства.
type memPlayer struct {
	stop chan struct{}
	done chan struct{}
}

func (p *memPlayer) Stop() {
	if p == nil {
		return
	}
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
	<-p.done
}

// pcmSource - PCM 16 бит стерео из mp3; loop - заново с начала, max - предел в байтах (0 - весь).
type pcmSource struct {
	data []byte
	loop bool
	max  int
	dec  *mp3.Decoder
	read int
}

func newPCMSource(data []byte, loop bool, maxMs int) (*pcmSource, int, error) {
	d, err := mp3.NewDecoder(bytes.NewReader(data))
	if err != nil {
		return nil, 0, err
	}
	s := &pcmSource{data: data, loop: loop, dec: d}
	if maxMs > 0 {
		s.max = d.SampleRate() * 4 * maxMs / 1000
	}
	return s, d.SampleRate(), nil
}

// fill заполняет buf; меньше len(buf) - звук кончился
func (s *pcmSource) fill(buf []byte) int {
	n := 0
	for n < len(buf) {
		if s.max > 0 && s.read >= s.max {
			return n
		}
		want := len(buf) - n
		if s.max > 0 && s.read+want > s.max {
			want = s.max - s.read
		}
		k, err := s.dec.Read(buf[n : n+want])
		n += k
		s.read += k
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) || !s.loop || s.read == 0 {
			return n
		}
		d, err := mp3.NewDecoder(bytes.NewReader(s.data))
		if err != nil {
			return n
		}
		s.dec, s.read = d, 0
	}
	return n
}

// scale применяет громкость 0-1000 к 16-битным отсчетам
func scale(b []byte, v int32) {
	if v >= 1000 {
		return
	}
	for i := 0; i+1 < len(b); i += 2 {
		x := int32(int16(uint16(b[i]) | uint16(b[i+1])<<8))
		x = x * v / 1000
		b[i], b[i+1] = byte(x), byte(x>>8)
	}
}

// playMem запускает mp3 из памяти. vol читается на каждом буфере.
func playMem(data []byte, loop bool, maxMs int, vol *atomic.Int32) (*memPlayer, error) {
	src, rate, err := newPCMSource(data, loop, maxMs)
	if err != nil {
		return nil, err
	}
	p := &memPlayer{stop: make(chan struct{}), done: make(chan struct{})}
	ready := make(chan error, 1)
	go p.run(src, rate, vol, ready)
	if err := <-ready; err != nil {
		return nil, err
	}
	return p, nil
}

func (p *memPlayer) run(src *pcmSource, rate int, vol *atomic.Int32, ready chan<- error) {
	defer close(p.done)
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	wf := waveFormatEx{FormatTag: 1, Channels: 2, SamplesPerSec: uint32(rate), AvgBytesPerSec: uint32(rate * 4), BlockAlign: 4, BitsPerSample: 16}
	var h uintptr
	if r, _, _ := procWaveOutOpen.Call(uintptr(unsafe.Pointer(&h)), waveMapper, uintptr(unsafe.Pointer(&wf)), 0, 0, 0); r != 0 {
		ready <- errors.New("waveOutOpen: ошибка " + strconv.Itoa(int(r)))
		return
	}
	ready <- nil

	size := rate * 4 * memBufMs / 1000
	hdrs := make([]waveHdr, memBufs)
	bufs := make([][]byte, memBufs)
	var pin runtime.Pinner
	defer pin.Unpin()
	hs := unsafe.Sizeof(waveHdr{})
	ended := false
	for i := range hdrs {
		bufs[i] = make([]byte, size)
		pin.Pin(&bufs[i][0])
		pin.Pin(&hdrs[i])
		hdrs[i].Data = &bufs[i][0]
		hdrs[i].BufferLength = uint32(size)
		procWaveOutPrepareHeader.Call(h, uintptr(unsafe.Pointer(&hdrs[i])), hs)
		hdrs[i].Flags |= whdrDone // свободен
	}
	write := func(i int) {
		n := src.fill(bufs[i])
		if n < size {
			ended = true
		}
		if n == 0 {
			return
		}
		scale(bufs[i][:n], vol.Load())
		hdrs[i].BufferLength = uint32(n)
		atomic.StoreUint32(&hdrs[i].Flags, atomic.LoadUint32(&hdrs[i].Flags)&^whdrDone)
		procWaveOutWrite.Call(h, uintptr(unsafe.Pointer(&hdrs[i])), hs)
	}
	stopped := false
	for !stopped {
		busy := 0
		for i := range hdrs {
			if atomic.LoadUint32(&hdrs[i].Flags)&whdrDone == 0 {
				busy++
				continue
			}
			if !ended {
				write(i)
				if atomic.LoadUint32(&hdrs[i].Flags)&whdrDone == 0 {
					busy++
				}
			}
		}
		if ended && busy == 0 {
			break
		}
		select {
		case <-p.stop:
			stopped = true
		case <-time.After(15 * time.Millisecond):
		}
	}
	procWaveOutReset.Call(h)
	for i := range hdrs {
		procWaveOutUnprepare.Call(h, uintptr(unsafe.Pointer(&hdrs[i])), hs)
	}
	procWaveOutClose.Call(h)
}

