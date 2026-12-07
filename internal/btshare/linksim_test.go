package btshare

import (
	"crypto/rand"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	alog "github.com/anacrolix/log"
	"github.com/anacrolix/torrent"
	"github.com/pion/logging"
	"github.com/pion/transport/v5/vnet"
	"github.com/pion/webrtc/v4"
)

// TestLinkSim: передача через соединение pion в виртуальной сети с
// задержкой и потерями, как у друга за VPN. Долгий, только по BT_SIM=1:
// BT_SIM=1 go test ./internal/btshare -run LinkSim -v
func TestLinkSim(t *testing.T) {
	if os.Getenv("BT_SIM") == "" {
		t.Skip("BT_SIM=1")
	}
	for _, c := range []struct {
		name    string
		delay   time.Duration // в одну сторону
		capMbit int
		loss    int // %
	}{
		{"RTT 50 мс, 200 Мбит/с", 25 * time.Millisecond, 200, 0},
		{"RTT 50 мс, 200 Мбит/с, потери 1%", 25 * time.Millisecond, 200, 1},
		{"RTT 100 мс, 200 Мбит/с", 50 * time.Millisecond, 200, 0},
		{"RTT 100 мс, без очереди", 50 * time.Millisecond, 0, 0},
		{"RTT 50 мс, без очереди", 25 * time.Millisecond, 0, 0},
		{"RTT 100 мс, 200 Мбит/с, потери 1%", 50 * time.Millisecond, 200, 1},
		{"RTT 50 мс, 50 Мбит/с, потери 2%", 25 * time.Millisecond, 50, 2},
		{"RTT 50 мс, узкий 20 Мбит/с", 25 * time.Millisecond, 20, 0},
	} {
		if only := os.Getenv("BT_SIM_CASE"); only != "" && !strings.Contains(c.name, only) {
			continue
		}
		t.Run(c.name, func(t *testing.T) {
			mbit := runLinkSim(t, c.delay, c.capMbit, c.loss, 32<<20)
			fmt.Printf("RESULT %s: %.0f Мбит/с\n", c.name, mbit)
		})
	}
}

func runLinkSim(t *testing.T, delay time.Duration, capMbit, lossPct, size int) float64 {
	lf := logging.NewDefaultLoggerFactory()
	lf.DefaultLogLevel = logging.LogLevelError
	wan, err := vnet.NewRouter(&vnet.RouterConfig{CIDR: "10.8.0.0/24", LoggerFactory: lf})
	if err != nil {
		t.Fatal(err)
	}
	netA, _ := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.8.0.1"}})
	netB, _ := vnet.NewNet(&vnet.NetConfig{StaticIPs: []string{"10.8.0.2"}})
	// к получателю (B): узкое место -> задержка -> потери; обратно только задержка
	loss, err := vnet.NewLossFilter(netB, lossPct, vnet.WithLossSeed(7))
	if err != nil {
		t.Fatal(err)
	}
	fwd, _ := vnet.NewDelayFilter(loss, vnet.WithDelay(delay))
	var bottleneck vnet.NIC = fwd
	if capMbit > 0 {
		tbf := vnet.NewTBFQueue(capMbit*1000*1000, 15000, int64(capMbit*1000*1000/8/10)) // очередь на 100 мс
		q, _ := vnet.NewQueue(fwd, tbf)
		defer q.Close()
		bottleneck = q
	}
	back, _ := vnet.NewDelayFilter(netA, vnet.WithDelay(delay))
	if err := wan.AddNet(back); err != nil {
		t.Fatal(err)
	}
	if err := wan.AddNet(bottleneck); err != nil {
		t.Fatal(err)
	}
	if err := wan.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = wan.Stop()
		_ = fwd.Close()
		_ = back.Close()
	}()
	var mu sync.Mutex
	nets := []*vnet.Net{netA, netB}
	testSettings = func(se *webrtc.SettingEngine) {
		mu.Lock()
		defer mu.Unlock()
		se.SetNet(nets[0])
		nets = nets[1:]
		// подбор настроек SCTP: BT_SIM_SCTP=rtomax_ms,mincwnd,fastrtx,castep
		if v := os.Getenv("BT_SIM_SCTP"); v != "" {
			var rto, minc, frtx, step int
			fmt.Sscanf(v, "%d,%d,%d,%d", &rto, &minc, &frtx, &step)
			if rto > 0 {
				se.SetSCTPRTOMax(time.Duration(rto) * time.Millisecond)
			}
			if minc > 0 {
				se.SetSCTPMinCwnd(uint32(minc))
			}
			if frtx > 0 {
				se.SetSCTPFastRtxWnd(uint32(frtx))
			}
			if step > 0 {
				se.SetSCTPCwndCAStep(uint32(step))
			}
		}
	}
	defer func() { testSettings = nil }()
	if os.Getenv("BT_SIM_NOREDIAL") != "" { // как до исправления
		old := redialEvery
		redialEvery = time.Hour
		defer func() { redialEvery = old }()
	}
	if os.Getenv("BT_SIM_LOG") != "" {
		testClientConfig = func(c *torrent.ClientConfig) { c.Logger = alog.Default.WithFilterLevel(alog.Debug) }
		defer func() { testClientConfig = nil }()
	}

	src := t.TempDir()
	path := filepath.Join(src, "file.bin")
	data := make([]byte, size)
	rand.Read(data)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	a := New(filepath.Join(t.TempDir(), "a"), func(string, ...any) {})
	b := New(filepath.Join(t.TempDir(), "b"), func(string, ...any) {})
	defer a.Stop()
	defer b.Stop()
	st, err := a.Share("b", path)
	if err != nil {
		t.Fatal(err)
	}
	var ih string
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(50 * time.Millisecond) {
		l := a.List("b")
		if len(l) == 1 && l[0].State == "seeding" {
			ih = l[0].IH
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("не прохешировалось: %+v", l)
		}
	}
	// как в Zeno: друг жмет «Принять», соединение pion предлагается потом (btTick)
	dst := t.TempDir()
	if err := b.Get("a", ih, st.Name, st.Size, dst); err != nil {
		t.Fatal(err)
	}
	offer, err := a.LinkOffer("b", nil)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := b.LinkAccept("a", offer, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.LinkAnswer("b", answer); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	var last int64
	for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
		s := b.List("a")[0]
		if s.State == "done" {
			break
		}
		done := int64(s.Progress * float64(size))
		t.Logf("%3.0fs %5.1f%% %6.1f Мбит/с via=%s", time.Since(start).Seconds(), s.Progress*100, float64(done-last)*8/1e6, s.Via)
		last = done
		if time.Now().After(deadline) {
			t.Errorf("не скачалось за 2 мин: %.1f%%", s.Progress*100)
			return s.Progress * float64(size) * 8 / time.Since(start).Seconds() / 1e6
		}
	}
	return float64(size) * 8 / time.Since(start).Seconds() / 1e6
}
