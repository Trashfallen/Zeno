package sysaudio

import (
	"math"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

// Сведение программ: тон из дочернего powershell (исключаем «чужой» процесс,
// чтобы свой попал) - сколько 10-мс окон в середине тона провалились.
// ZENO_AUDIO_TEST=1 go test ./internal/sysaudio -run MixAllLive -v
func TestMixAllLive(t *testing.T) {
	wav := os.Getenv("ZENO_TONE_WAV")
	if os.Getenv("ZENO_AUDIO_TEST") == "" || wav == "" {
		t.Skip("ZENO_AUDIO_TEST=1 ZENO_TONE_WAV=<wav 1 кГц>")
	}
	var mu sync.Mutex
	var buf []float32
	stop, err := StartAllExcept(4, func(b []float32) { mu.Lock(); buf = append(buf, b...); mu.Unlock() }, func(n int) { t.Logf("программ: %d", n) })
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("powershell", "-NoProfile", "-Command", "(New-Object Media.SoundPlayer '"+wav+"').PlaySync()")
	_ = cmd.Start()
	time.Sleep(9 * time.Second)
	stop()
	_ = cmd.Process.Kill()
	mu.Lock()
	defer mu.Unlock()
	const win = 480 * Channels
	var rms []float64
	for i := 0; i+win <= len(buf); i += win {
		s := 0.0
		for _, v := range buf[i : i+win] {
			s += float64(v) * float64(v)
		}
		rms = append(rms, math.Sqrt(s/win))
	}
	// середина звучания: от первого громкого окна + 2.5 с (новая программа подхватывается до 2 с) до конца - 0.5 с
	first, last := -1, -1
	for i, r := range rms {
		if r > 0.005 {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		t.Fatal("тон не захвачен")
	}
	gaps, total := 0, 0
	for i := first + 5; i < last-50; i++ {
		total++
		if rms[i] < 0.006 {
			gaps++
		}
	}
	t.Logf("кадров %d, тон с %.2f с, окон в середине %d, провалов %d", len(buf)/Channels, float64(first)/100, total, gaps)
	if total > 0 && float64(gaps)/float64(total) > 0.01 {
		t.Fatal("звук прерывается")
	}
}
