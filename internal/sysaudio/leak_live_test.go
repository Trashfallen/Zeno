package sysaudio

import (
	"math"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

// Утечка своего звука в «все, кроме Zeno» на работающем Zeno:
// ZENO_LEAK_PID=<pid Zeno.exe> go test ./internal/sysaudio -run LeakLive -v
// A - только дерево Zeno (голос друга), B - все, кроме Zeno. Если B похож на A,
// голос друга уходит в трансляцию. Звук нигде не сохраняется.
func TestLeakLive(t *testing.T) {
	pid, _ := strconv.Atoi(os.Getenv("ZENO_LEAK_PID"))
	if pid == 0 {
		t.Skip("ZENO_LEAK_PID не задан")
	}
	sec, _ := strconv.Atoi(os.Getenv("ZENO_LEAK_SEC"))
	if sec == 0 {
		sec = 20
	}
	var mu sync.Mutex
	var a, b []float32
	stopA, err := Start(Options{PID: uint32(pid)}, func(x []float32) { mu.Lock(); a = append(a, x...); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	stopB, err := Start(Options{ExcludePID: uint32(pid)}, func(x []float32) { mu.Lock(); b = append(b, x...); mu.Unlock() })
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Duration(sec) * time.Second)
	stopA()
	stopB()
	// окна по 100 мс: громкость A, громкость B и корреляция там, где в A есть звук
	const win = 4800 * 2
	n := min(len(a), len(b)) / win
	loud, leak := 0, 0
	best := 0.0
	for w := 0; w < n; w++ {
		var aa, bb float64
		for i := w * win; i < (w+1)*win; i++ {
			aa += float64(a[i]) * float64(a[i])
			bb += float64(b[i]) * float64(b[i])
		}
		ra, rb := math.Sqrt(aa/win), math.Sqrt(bb/win)
		if ra < 0.005 {
			continue
		}
		loud++
		// корреляция со сдвигом до 30 мс
		for lag := -2880; lag <= 2880; lag += 16 {
			var ab, a2, b2 float64
			for i := w*win + 3000; i < (w+1)*win-3000; i += 2 {
				x, y := float64(a[i]), float64(b[i+lag])
				ab += x * y
				a2 += x * x
				b2 += y * y
			}
			if a2 > 0 && b2 > 0 {
				c := ab / math.Sqrt(a2*b2)
				if c > best {
					best = c
				}
				if c > 0.5 {
					leak++
					break
				}
			}
		}
		_ = rb
	}
	t.Logf("окон по 100 мс: %d, со звуком Zeno: %d, из них звук Zeno есть и в «все, кроме Zeno»: %d, лучшая корреляция %.2f", n, loud, leak, best)
}
