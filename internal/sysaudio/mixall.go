package sysaudio

// «Весь звук, кроме Zeno» сведением отдельных программ.
//
// Режим process loopback «все, кроме дерева процесса» не работает на
// устройствах с пространственным звуком: у Razer Kraken V4 на канале Game
// (THX Spatial) звук Zeno попадал в захват целиком, и друг слышал в трансляции
// свой голос. Режим «только дерево процесса» работает везде. Поэтому звук
// берется от каждой программы со звуковым сеансом отдельно (кроме Zeno и его
// дочерних процессов) и сводится здесь. Список программ обновляется раз в секунду.

import (
	"runtime"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	clsidMMDeviceEnumerator = windows.GUID{Data1: 0xBCDE0395, Data2: 0xE52F, Data3: 0x467C, Data4: [8]byte{0x8E, 0x3D, 0xC4, 0x57, 0x92, 0x91, 0x69, 0x2E}}
	iidIMMDeviceEnumerator  = windows.GUID{Data1: 0xA95664D2, Data2: 0x9614, Data3: 0x4F35, Data4: [8]byte{0xA7, 0x46, 0xDE, 0x8D, 0xB6, 0x36, 0x17, 0xE6}}
	iidSessionManager2      = windows.GUID{Data1: 0x77AA99A0, Data2: 0x1BD6, Data3: 0x484F, Data4: [8]byte{0x8B, 0xC7, 0x2C, 0x65, 0x4C, 0x9A, 0x9B, 0x6F}}
	iidSessionControl2      = windows.GUID{Data1: 0xbfb7ff88, Data2: 0x7239, Data3: 0x4fc9, Data4: [8]byte{0x8f, 0xa2, 0x07, 0xc9, 0x50, 0xbe, 0x9c, 0x6d}}
	pCoCreateInstance       = ole32.NewProc("CoCreateInstance")
)

const (
	mixMaxSources = 32
	mixTick       = 10 * time.Millisecond
	mixDelay      = 40 * time.Millisecond // запас на неровную доставку пакетов источников
	mixMaxBuf     = Rate / 5              // больше 200 мс у источника - лишнее выбрасываем
)

// sessionPIDs - процессы, у которых есть звуковой сеанс на любом активном
// устройстве вывода. Звать в потоке с CoInitializeEx.
func sessionPIDs() map[uint32]bool {
	out := map[uint32]bool{}
	var e unsafe.Pointer
	if r, _, _ := pCoCreateInstance.Call(uintptr(unsafe.Pointer(&clsidMMDeviceEnumerator)), 0, 1,
		uintptr(unsafe.Pointer(&iidIMMDeviceEnumerator)), uintptr(unsafe.Pointer(&e))); r != 0 || e == nil {
		return out
	}
	en := com{e}
	defer en.release()
	var col unsafe.Pointer
	if en.call(3, 0, 1, uintptr(unsafe.Pointer(&col))) != 0 || col == nil { // EnumAudioEndpoints(eRender, ACTIVE)
		return out
	}
	c := com{col}
	defer c.release()
	var n uint32
	c.call(3, uintptr(unsafe.Pointer(&n)))
	for i := uint32(0); i < n; i++ {
		var d unsafe.Pointer
		if c.call(4, uintptr(i), uintptr(unsafe.Pointer(&d))) != 0 || d == nil {
			continue
		}
		dev := com{d}
		var sm unsafe.Pointer
		if dev.call(3, uintptr(unsafe.Pointer(&iidSessionManager2)), 23, 0, uintptr(unsafe.Pointer(&sm))) == 0 && sm != nil {
			var se unsafe.Pointer
			if (com{sm}).call(5, uintptr(unsafe.Pointer(&se))) == 0 && se != nil { // GetSessionEnumerator
				var cnt int32
				(com{se}).call(3, uintptr(unsafe.Pointer(&cnt)))
				for j := int32(0); j < cnt; j++ {
					var s unsafe.Pointer
					if (com{se}).call(4, uintptr(j), uintptr(unsafe.Pointer(&s))) != 0 || s == nil {
						continue
					}
					var s2 unsafe.Pointer
					if (com{s}).call(0, uintptr(unsafe.Pointer(&iidSessionControl2)), uintptr(unsafe.Pointer(&s2))) == 0 && s2 != nil {
						var pid uint32
						var st int32
						sc := com{s2}
						sc.call(14, uintptr(unsafe.Pointer(&pid))) // GetProcessId
						sc.call(3, uintptr(unsafe.Pointer(&st)))   // GetState: 2 - закрыт
						if pid != 0 && st != 2 {
							out[pid] = true
						}
						sc.release()
					}
					(com{s}).release()
				}
				(com{se}).release()
			}
			(com{sm}).release()
		}
		dev.release()
	}
	return out
}

// parents - родитель каждого процесса
func parents() map[uint32]uint32 {
	out := map[uint32]uint32{}
	h, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return out
	}
	defer windows.CloseHandle(h)
	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	for err = windows.Process32First(h, &pe); err == nil; err = windows.Process32Next(h, &pe) {
		out[pe.ProcessID] = pe.ParentProcessID
	}
	return out
}

// inTree: pid - это root или его потомок
func inTree(par map[uint32]uint32, pid, root uint32) bool {
	for i := 0; i < 64 && pid != 0; i++ {
		if pid == root {
			return true
		}
		next, ok := par[pid]
		if !ok || next == pid {
			return false
		}
		pid = next
	}
	return false
}

// pickSources - чьи деревья захватывать: программы со звуком вне дерева
// exclude, без потомков уже выбранных (их звук и так в дереве предка).
func pickSources(sessions map[uint32]bool, par map[uint32]uint32, exclude uint32) map[uint32]bool {
	out := map[uint32]bool{}
	for pid := range sessions {
		if inTree(par, pid, exclude) {
			continue
		}
		covered := false
		for other := range sessions {
			if other != pid && !inTree(par, other, exclude) && inTree(par, pid, other) {
				covered = true
				break
			}
		}
		if !covered {
			out[pid] = true
		}
	}
	return out
}

type mixSource struct {
	stop func()
	mu   sync.Mutex
	buf  []float32
}

// StartAllExcept - звук всех программ, кроме дерева процесса exclude, одним
// потоком (float32, 2 канала, 48 кГц). onChange сообщает, сколько программ
// сейчас сводится (для журнала), может быть nil.
func StartAllExcept(exclude uint32, fn func([]float32), onChange func(n int)) (stop func(), err error) {
	quit := make(chan struct{})
	var wg sync.WaitGroup
	var mu sync.Mutex
	sources := map[uint32]*mixSource{}
	failed := map[uint32]time.Time{} // не захватился - не пробуем снова минуту

	scan := func() {
		ses := sessionPIDs()
		pick := pickSources(ses, parents(), exclude)
		mu.Lock()
		var drop []*mixSource
		for pid, s := range sources {
			if !pick[pid] {
				drop = append(drop, s)
				delete(sources, pid)
			}
		}
		var add []uint32
		for pid := range pick {
			if sources[pid] == nil && time.Since(failed[pid]) > time.Minute && len(sources)+len(add) < mixMaxSources {
				add = append(add, pid)
			}
		}
		mu.Unlock()
		for _, s := range drop {
			s.stop()
		}
		for _, pid := range add {
			src := &mixSource{}
			st, err := Start(Options{PID: pid}, func(b []float32) {
				src.mu.Lock()
				src.buf = append(src.buf, b...)
				if over := len(src.buf) - mixMaxBuf*Channels; over > 0 {
					src.buf = src.buf[over:]
				}
				src.mu.Unlock()
			})
			mu.Lock()
			if err != nil {
				failed[pid] = time.Now()
			} else {
				src.stop = st
				sources[pid] = src
			}
			mu.Unlock()
		}
		if onChange != nil && (len(drop) > 0 || len(add) > 0) {
			mu.Lock()
			n := len(sources)
			mu.Unlock()
			onChange(n)
		}
	}

	// список программ - в своем потоке с COM
	ready := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		runtimeLockAndCOM(func() {
			scan()
			close(ready)
			t := time.NewTicker(time.Second)
			defer t.Stop()
			for {
				select {
				case <-quit:
					return
				case <-t.C:
					scan()
				}
			}
		})
	}()
	<-ready

	// сведение: каждые 10 мс столько кадров, сколько прошло времени, с отставанием mixDelay
	wg.Add(1)
	go func() {
		defer wg.Done()
		start := time.Now()
		var done int64
		t := time.NewTicker(mixTick)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
			}
			due := int64(time.Since(start)-mixDelay) * Rate / int64(time.Second)
			n := int(due - done)
			if n <= 0 {
				continue
			}
			if n > Rate/2 {
				n = Rate / 2 // поток долго стоял - не догоняем больше полсекунды
			}
			done = due
			out := make([]float32, n*Channels)
			mu.Lock()
			list := make([]*mixSource, 0, len(sources))
			for _, s := range sources {
				list = append(list, s)
			}
			mu.Unlock()
			for _, s := range list {
				s.mu.Lock()
				k := min(len(s.buf), len(out))
				for i := 0; i < k; i++ {
					out[i] += s.buf[i]
				}
				s.buf = s.buf[k:]
				s.mu.Unlock()
			}
			for i, v := range out {
				if v > 1 {
					out[i] = 1
				} else if v < -1 {
					out[i] = -1
				}
			}
			fn(out)
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			close(quit)
			wg.Wait()
			mu.Lock()
			list := sources
			sources = map[uint32]*mixSource{}
			mu.Unlock()
			for _, s := range list {
				s.stop()
			}
		})
	}, nil
}

// runtimeLockAndCOM выполняет f в закрепленном потоке с COM (MTA).
func runtimeLockAndCOM(f func()) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	pCoInitializeEx.Call(0, 0)
	defer pCoUninitialize.Call()
	f()
}
