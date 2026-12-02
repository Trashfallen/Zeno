package sysaudio

import (
	"math"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"
)

// Живой тест: ZENO_AUDIO_TEST=1 go test ./internal/sysaudio -run Live -v
// Пока идет захват, звук Windows играет отдельный процесс (powershell) - он
// должен попасть в захват. Тишина без звуков не ошибка, проверяется только громкость.
func TestLoopbackLive(t *testing.T) {
	if os.Getenv("ZENO_AUDIO_TEST") == "" {
		t.Skip("ZENO_AUDIO_TEST=1 для живого теста")
	}
	var o Options
	if os.Getenv("ZENO_AUDIO_INCLUDE") != "" {
		o.PID = uint32(os.Getpid()) // только свой процесс и дети: должен быть слышен только powershell
	}
	var mu sync.Mutex
	var frames int
	var sum float64
	var peak float32
	stop, err := Start(o, func(b []float32) {
		mu.Lock()
		defer mu.Unlock()
		frames += len(b) / Channels
		for _, v := range b {
			sum += float64(v) * float64(v)
			if v > peak {
				peak = v
			}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("powershell", "-NoProfile", "-Command",
		`(New-Object Media.SoundPlayer 'C:\Windows\Media\Windows Notify System Generic.wav').PlaySync(); (New-Object Media.SoundPlayer 'C:\Windows\Media\Alarm01.wav').PlaySync()`)
	start := time.Now()
	if err := cmd.Run(); err != nil {
		t.Logf("звук не сыгран: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	stop()
	el := time.Since(start)
	mu.Lock()
	defer mu.Unlock()
	rms := 0.0
	if frames > 0 {
		rms = math.Sqrt(sum / float64(frames*Channels))
	}
	t.Logf("за %v: кадров %d (%.0f к/с), RMS %.4f, пик %.3f", el, frames, float64(frames)/el.Seconds(), rms, peak)
	if os.Getenv("ZENO_AUDIO_INCLUDE") == "" && (frames == 0 || peak < 0.01) {
		t.Fatal("звук системы не захвачен")
	}
}

// Исключение своего дерева: два захвата сразу - «только свое» (A) и «все, кроме
// своего» (B). Звук играет ребенок теста; если B его не исключает, A и B похожи.
func TestLoopbackExcludeLive(t *testing.T) {
	if os.Getenv("ZENO_AUDIO_TEST") == "" {
		t.Skip("ZENO_AUDIO_TEST=1 для живого теста")
	}
	var mu sync.Mutex
	var a, b []float32
	stopA, err := Start(Options{PID: uint32(os.Getpid())}, func(x []float32) { mu.Lock(); a = append(a, x...); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	stopB, err := Start(Options{}, func(x []float32) { mu.Lock(); b = append(b, x...); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	_ = exec.Command("powershell", "-NoProfile", "-Command",
		`(New-Object Media.SoundPlayer 'C:\Windows\Media\Alarm01.wav').PlaySync()`).Run()
	time.Sleep(300 * time.Millisecond)
	stopA()
	stopB()
	n := min(len(a), len(b))
	// лучшая корреляция по сдвигу до 50 мс (захваты стартуют не одновременно)
	best := 0.0
	for lag := -4800; lag <= 4800; lag += 2 {
		var ab, aa, bb float64
		for i := 9600; i < n-9600; i += 4 {
			j := i + lag
			x, y := float64(a[i]), float64(b[j])
			ab += x * y
			aa += x * x
			bb += y * y
		}
		if aa > 0 && bb > 0 {
			if c := ab / math.Sqrt(aa*bb); c > best {
				best = c
			}
		}
	}
	energy := func(s []float32) float64 {
		e := 0.0
		for _, v := range s {
			e += float64(v) * float64(v)
		}
		return math.Sqrt(e / float64(max(1, len(s))))
	}
	t.Logf("A (свое) RMS %.4f, B (кроме своего) RMS %.4f, корреляция %.3f", energy(a), energy(b), best)
	if energy(a) < 0.001 {
		t.Fatal("звук теста не захвачен даже в A")
	}
	if best > 0.3 {
		t.Fatal("звук своего дерева процессов попал в B")
	}
}
