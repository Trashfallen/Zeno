package screenpick

import (
	"bytes"
	"errors"
	"image/jpeg"
	"unsafe"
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
