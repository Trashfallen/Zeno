package screenpick

import (
	"bytes"
	"errors"
	"image/jpeg"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Frame - снимок источника для превью у себя во время своего захвата
// (картинку другу шлет nativecap, браузерный захват не нужен). Копия с экрана
// без CAPTUREBLT (с ним мигает курсор); окно - его прямоугольник на экране, без
// PrintWindow: он заставляет окно перерисоваться, игре это лишняя нагрузка.
// Ширина не больше maxW. Свернутое окно - ошибка, страница оставит прошлый кадр.
func Frame(id string, maxW int) ([]byte, error) {
	s, ok := Find(id)
	if !ok {
		return nil, errors.New("источник пропал")
	}
	rc := s.rc
	if s.Kind == "window" {
		if v, _, _ := pIconic.Call(s.hwnd); v != 0 {
			return nil, errors.New("окно свернуто")
		}
		if r, _, _ := pRect.Call(s.hwnd, uintptr(unsafe.Pointer(&rc))); r == 0 {
			return nil, errors.New("окно закрыто")
		}
	}
	if rc.w() <= 0 || rc.h() <= 0 {
		return nil, errors.New("пустой источник")
	}
	maxW = min(max(maxW, 160), 1920)
	w, h := int32(maxW), int32(float64(maxW)*float64(rc.h())/float64(rc.w()))
	if rc.w() < w {
		w, h = rc.w(), rc.h()
	}
	w, h = w&^1, max(h&^1, 2)
	screen, _, _ := pGetDC.Call(0)
	if screen == 0 {
		return nil, errors.New("GetDC")
	}
	defer pRelDC.Call(0, screen)
	dst, _, _ := pMemDC.Call(screen)
	bmp, _, _ := pMemBmp.Call(screen, uintptr(w), uintptr(h))
	defer pDelDC.Call(dst)
	defer pDelObj.Call(bmp)
	pSelect.Call(dst, bmp)
	// COLORONCOLOR, а не HALFTONE: снимок 3440x1440 28 мс против 40, для превью хватает
	pStrMod.Call(dst, 3)
	pStr.Call(dst, 0, 0, uintptr(w), uintptr(h), screen, uintptr(rc.Left), uintptr(rc.Top), uintptr(rc.w()), uintptr(rc.h()), srcCopy)
	img := readBitmap(dst, bmp, int(w), int(h))
	if img == nil {
		return nil, errors.New("GetDIBits")
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 70}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ProcessID - процесс, чей звук брать при трансляции окна (0 - экран или окно
// пропало). У приложений Магазина окно рисует ApplicationFrameHost, а звук
// играет процесс приложения - его окно CoreWindow лежит внутри рамки.
func (s Source) ProcessID() uint32 {
	if s.Kind != "window" || s.hwnd == 0 {
		return 0
	}
	var pid uint32
	pPID.Call(s.hwnd, uintptr(unsafe.Pointer(&pid)))
	if className(s.hwnd) == "ApplicationFrameWindow" {
		if c := frameChild(s.hwnd, pid); c != 0 {
			return c
		}
	}
	return pid
}

var (
	fcMu    sync.Mutex
	fcOwner uint32
	fcFound uint32
	fcCb    = windows.NewCallback(func(h, _ uintptr) uintptr {
		var pid uint32
		pPID.Call(h, uintptr(unsafe.Pointer(&pid)))
		if pid != 0 && pid != fcOwner {
			fcFound = pid
			return 0
		}
		return 1
	})
)

// frameChild - процесс дочернего окна с другим PID, чем у рамки.
func frameChild(h uintptr, owner uint32) uint32 {
	fcMu.Lock()
	defer fcMu.Unlock()
	fcOwner, fcFound = owner, 0
	pEnumCW.Call(h, fcCb, 0)
	return fcFound
}
