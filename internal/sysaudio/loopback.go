// Package sysaudio - звук системы для трансляции без браузерного захвата.
//
// WASAPI process loopback (Windows 10 2004+). По умолчанию «все, кроме дерева
// процессов Zeno»: голос друга и звуки программы (их играет WebView2 - дочерние
// процессы Zeno) обратно другу не уходят, как restrictOwnAudio в браузере.
// При трансляции окна - «только дерево процессов этого окна» (Options.PID).
// Все через COM без CGO. Номера методов - по порядку в audioclient.h.
package sysaudio

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Формат, который отдает Start: float32, два канала, 48 кГц, кадры подряд (L R L R ...).
const (
	Rate     = 48000
	Channels = 2
)

var (
	mmdev           = windows.NewLazySystemDLL("mmdevapi.dll")
	ole32           = windows.NewLazySystemDLL("ole32.dll")
	pActivate       = mmdev.NewProc("ActivateAudioInterfaceAsync")
	pCoInitializeEx = ole32.NewProc("CoInitializeEx")
	pCoUninitialize = ole32.NewProc("CoUninitialize")

	iidUnknown       = windows.GUID{Data1: 0x00000000, Data2: 0x0000, Data3: 0x0000, Data4: [8]byte{0xc0, 0, 0, 0, 0, 0, 0, 0x46}}
	iidAgile         = windows.GUID{Data1: 0x94ea2b94, Data2: 0xe9cc, Data3: 0x49e0, Data4: [8]byte{0xc0, 0xff, 0xee, 0x64, 0xca, 0x8f, 0x5b, 0x90}}
	iidCompletion    = windows.GUID{Data1: 0x41d949ab, Data2: 0x9862, Data3: 0x444a, Data4: [8]byte{0x80, 0xf6, 0xc2, 0x61, 0x33, 0x4d, 0xa5, 0xeb}}
	iidAudioClient   = windows.GUID{Data1: 0x1cb9ad4c, Data2: 0xdbfa, Data3: 0x4c32, Data4: [8]byte{0xb1, 0x78, 0xc2, 0xf5, 0x68, 0xa7, 0x03, 0xb2}}
	iidCaptureClient = windows.GUID{Data1: 0xc8adbd64, Data2: 0xe71e, Data3: 0x48a0, Data4: [8]byte{0xa4, 0xde, 0x18, 0x5c, 0x39, 0x5c, 0xd3, 0x17}}

	// ErrUnsupported - Windows старше 10 2004, process loopback нет.
	ErrUnsupported = errors.New("звук системы без браузера требует Windows 10 2004 или новее")
)

const (
	streamLoopback      = 0x00020000
	streamEventCallback = 0x00040000
	streamSrcDefault    = 0x08000000
	streamAutoConvert   = 0x80000000
	bufferSilent        = 0x2
)

// com - указатель на COM-объект (первое поле объекта - таблица методов).
type com struct{ p unsafe.Pointer }

// uintptrescapes: аргументы - часто uintptr(unsafe.Pointer(&x)) из вызывающей
// функции; без директивы x может остаться на стеке горутины, а стек - переехать
// до вызова (так падал nativecap в 0.7.2-0.7.3).
//
//go:uintptrescapes
func (o com) call(i int, args ...uintptr) uintptr {
	vtbl := *(**[32]uintptr)(o.p)
	r, _, _ := syscall.SyscallN(vtbl[i], append([]uintptr{uintptr(o.p)}, args...)...)
	return r
}

func (o com) release() {
	if o.p != nil {
		o.call(2)
	}
}

// ---------- обработчик завершения ActivateAudioInterfaceAsync ----------

// handler - свой COM-объект IActivateAudioInterfaceCompletionHandler. Windows
// зовет его из своего потока, поэтому объект «гибкий» (IAgileObject).
type handler struct {
	vtbl *[4]uintptr
	refs int32
	once sync.Once
	done chan struct{}
}

var (
	vtblOnce sync.Once
	vtbl     [4]uintptr
	liveMu   sync.Mutex
	live     = map[uintptr]*handler{} // держим объект, пока Windows может его звать
)

func handlerOf(this uintptr) *handler {
	liveMu.Lock()
	defer liveMu.Unlock()
	return live[this]
}

func newHandler() *handler {
	vtblOnce.Do(func() {
		vtbl[0] = windows.NewCallback(func(this uintptr, riid *windows.GUID, ppv *uintptr) uintptr {
			if *riid == iidUnknown || *riid == iidAgile || *riid == iidCompletion {
				*ppv = this
				if h := handlerOf(this); h != nil {
					atomic.AddInt32(&h.refs, 1)
				}
				return 0
			}
			*ppv = 0
			return 0x80004002 // E_NOINTERFACE
		})
		vtbl[1] = windows.NewCallback(func(this uintptr) uintptr {
			if h := handlerOf(this); h != nil {
				return uintptr(atomic.AddInt32(&h.refs, 1))
			}
			return 1
		})
		vtbl[2] = windows.NewCallback(func(this uintptr) uintptr {
			if h := handlerOf(this); h != nil {
				return uintptr(atomic.AddInt32(&h.refs, -1))
			}
			return 0
		})
		vtbl[3] = windows.NewCallback(func(this, op uintptr) uintptr {
			if h := handlerOf(this); h != nil {
				h.once.Do(func() { close(h.done) })
			}
			return 0
		})
	})
	h := &handler{vtbl: &vtbl, refs: 1, done: make(chan struct{})}
	liveMu.Lock()
	live[uintptr(unsafe.Pointer(h))] = h
	liveMu.Unlock()
	return h
}

func (h *handler) forget() {
	liveMu.Lock()
	delete(live, uintptr(unsafe.Pointer(h)))
	liveMu.Unlock()
}

// Options - чей звук брать. PID == 0: все, кроме Zeno. Иначе только процесс
// PID и его дети (игра, браузер с процессом звука и т.п.).
type Options struct {
	PID uint32
	// ExcludePID - чей звук не брать (вместе с детьми), если PID == 0; 0 - свой процесс
	ExcludePID uint32
}

// ---------- захват ----------

type waveFormat struct {
	tag, channels   uint16
	rate, avg       uint32
	align, bits, cb uint16
}

// Start начинает захват звука системы без звука Zeno. fn получает куски
// float32 (кадры L R подряд) из потока захвата; копию можно хранить. stop
// останавливает захват и ждет его конца.
func Start(o Options, fn func([]float32)) (stop func(), err error) {
	if pActivate.Find() != nil {
		return nil, ErrUnsupported
	}
	quit := make(chan struct{})
	ended := make(chan struct{})
	started := make(chan error, 1)
	go func() {
		defer close(ended)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		pCoInitializeEx.Call(0, 0) // COINIT_MULTITHREADED
		defer pCoUninitialize.Call()
		run(o, fn, quit, started)
	}()
	if err := <-started; err != nil {
		<-ended
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() { close(quit) })
		<-ended
	}, nil
}

func run(o Options, fn func([]float32), quit <-chan struct{}, started chan<- error) {
	client, err := activate(o)
	if err != nil {
		started <- err
		return
	}
	defer client.release()

	wf := waveFormat{tag: 3, channels: Channels, rate: Rate, avg: Rate * Channels * 4, align: Channels * 4, bits: 32} // WAVE_FORMAT_IEEE_FLOAT
	if hr := client.call(3, 0, streamLoopback|streamEventCallback|streamAutoConvert|streamSrcDefault,
		200000, 0, uintptr(unsafe.Pointer(&wf)), 0); hr != 0 {
		started <- fmt.Errorf("IAudioClient.Initialize: %#x", uint32(hr))
		return
	}
	ev, err := windows.CreateEvent(nil, 0, 0, nil)
	if err != nil {
		started <- err
		return
	}
	defer windows.CloseHandle(ev)
	if hr := client.call(13, uintptr(ev)); hr != 0 {
		started <- fmt.Errorf("SetEventHandle: %#x", uint32(hr))
		return
	}
	var p unsafe.Pointer
	if hr := client.call(14, uintptr(unsafe.Pointer(&iidCaptureClient)), uintptr(unsafe.Pointer(&p))); hr != 0 || p == nil {
		started <- fmt.Errorf("GetService(IAudioCaptureClient): %#x", uint32(hr))
		return
	}
	capt := com{p}
	defer capt.release()
	if hr := client.call(10); hr != 0 {
		started <- fmt.Errorf("IAudioClient.Start: %#x", uint32(hr))
		return
	}
	defer client.call(11)
	started <- nil

	for {
		select {
		case <-quit:
			return
		default:
		}
		windows.WaitForSingleObject(ev, 100)
		for {
			var n uint32
			if hr := capt.call(5, uintptr(unsafe.Pointer(&n))); hr != 0 || n == 0 {
				break
			}
			var data unsafe.Pointer
			var frames, flags uint32
			if hr := capt.call(3, uintptr(unsafe.Pointer(&data)), uintptr(unsafe.Pointer(&frames)),
				uintptr(unsafe.Pointer(&flags)), 0, 0); hr != 0 {
				break
			}
			buf := make([]float32, int(frames)*Channels)
			if flags&bufferSilent == 0 && data != nil && frames > 0 {
				copy(buf, unsafe.Slice((*float32)(data), len(buf)))
			}
			capt.call(4, uintptr(frames))
			if len(buf) > 0 {
				fn(buf)
			}
		}
	}
}

// activate получает IAudioClient виртуального устройства process loopback.
func activate(o Options) (com, error) {
	params := struct {
		typ  int32 // AUDIOCLIENT_ACTIVATION_TYPE_PROCESS_LOOPBACK
		pid  uint32
		mode int32 // 0 - только дерево процесса, 1 - все, кроме него
	}{1, uint32(os.Getpid()), 1}
	if o.PID != 0 {
		params.pid, params.mode = o.PID, 0
	} else if o.ExcludePID != 0 {
		params.pid = o.ExcludePID
	}
	pv := struct { // PROPVARIANT с VT_BLOB
		vt         uint16
		r1, r2, r3 uint16
		size       uint32
		_          uint32
		data       unsafe.Pointer
	}{vt: 65, size: uint32(unsafe.Sizeof(params)), data: unsafe.Pointer(&params)}
	path, _ := windows.UTF16PtrFromString(`VAD\Process_Loopback`)

	h := newHandler()
	var op unsafe.Pointer
	hr, _, _ := pActivate.Call(uintptr(unsafe.Pointer(path)), uintptr(unsafe.Pointer(&iidAudioClient)),
		uintptr(unsafe.Pointer(&pv)), uintptr(unsafe.Pointer(h)), uintptr(unsafe.Pointer(&op)))
	runtime.KeepAlive(&params)
	if hr != 0 || op == nil {
		h.forget()
		return com{}, fmt.Errorf("ActivateAudioInterfaceAsync: %#x", uint32(hr))
	}
	opc := com{op}
	defer opc.release()
	select {
	case <-h.done:
	case <-time.After(5 * time.Second):
		// объект оставляем в live: Windows еще может позвать его
		return com{}, errors.New("ActivateAudioInterfaceAsync: нет ответа 5 с")
	}
	defer h.forget()
	var actHR int32
	var unk unsafe.Pointer
	if hr := opc.call(3, uintptr(unsafe.Pointer(&actHR)), uintptr(unsafe.Pointer(&unk))); hr != 0 || actHR != 0 || unk == nil {
		if unk != nil {
			com{unk}.release()
		}
		return com{}, fmt.Errorf("GetActivateResult: %#x / %#x", uint32(hr), uint32(actHR))
	}
	return com{unk}, nil
}
