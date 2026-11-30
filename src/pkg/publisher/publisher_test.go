package publisher

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"cc-tp2-pl7-g04/pkg/config"
	"cc-tp2-pl7-g04/pkg/protocol"
)

// fakeBroker aceita a sessão SubControl e recebe EventCast. drop(n, seq)
// decide se a n-ésima cópia (1, 2, ...) de um datagrama é "perdida" (sem ACK).
type fakeBroker struct {
	addr string
	mu   sync.Mutex
	got  map[uint16]int // cópias recebidas por SeqNum
}

func startFakeBroker(t *testing.T, drop func(copy int) bool) *fakeBroker {
	t.Helper()
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fb := &fakeBroker{addr: ln.Addr().String(), got: map[uint16]int{}}
	t.Cleanup(func() { udp.Close(); ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				h, _, err := protocol.ReadFrame(c, 2*time.Second)
				if err != nil {
					return
				}
				port := protocol.EncodeDataPort(uint16(udp.LocalAddr().(*net.UDPAddr).Port))
				protocol.WriteFrame(c, protocol.NewHeader(protocol.TypeResp, protocol.FlagOK, h.Seq, len(port)), port)
				protocol.ReadFrame(c, 0) // mantém a sessão aberta
			}()
		}
	}()
	go func() {
		buf := make([]byte, 2048)
		for {
			n, from, err := udp.ReadFromUDP(buf)
			if err != nil {
				return
			}
			h, ev, err := protocol.DecodeDatagram(buf[:n])
			if err != nil {
				continue
			}
			fb.mu.Lock()
			fb.got[h.Seq]++
			cp := fb.got[h.Seq]
			fb.mu.Unlock()
			if drop(cp) {
				continue
			}
			a, _ := protocol.EncodeAck(h.Seq, ev.MessageID)
			udp.WriteToUDP(a, from)
		}
	}()
	return fb
}

func runPublisher(t *testing.T, fb *fakeBroker, qos, count int, drain time.Duration) (lines []string, elapsed time.Duration) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "pub.log")
	cfg := &config.Config{
		BrokerControl: fb.addr, LogPath: logPath, Drain: drain,
		Publish: []config.PublishSpec{{Topic: "north/station7/temperature", QoS: qos, Count: count, Rate: 20}},
	}
	start := time.Now()
	if err := Run(context.Background(), "p1", cfg); err != nil {
		t.Fatal(err)
	}
	elapsed = time.Since(start)
	b, _ := os.ReadFile(logPath)
	if s := strings.TrimSpace(string(b)); s != "" {
		lines = strings.Split(s, "\n")
	}
	return lines, elapsed
}

// Perda de dados e de ACKs: as duas primeiras cópias de cada datagrama são
// perdidas; o publicador retransmite até ser confirmado e o log tem UMA
// linha por publicação (as retransmissões não se registam).
func TestRetransmitsUntilAckedLogsOnce(t *testing.T) {
	fb := startFakeBroker(t, func(copy int) bool { return copy <= 2 })
	lines, _ := runPublisher(t, fb, 1, 5, 10*time.Second)
	if len(lines) != 5 {
		t.Fatalf("esperadas 5 linhas de log, obteve %d", len(lines))
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	for seq, n := range fb.got {
		if n < 3 {
			t.Fatalf("seq %d: esperadas >=3 cópias (2 perdidas), obteve %d", seq, n)
		}
	}
}

// drain: com tudo confirmado, termina logo (muito antes de drain).
func TestDrainEndsEarlyWhenAllAcked(t *testing.T) {
	fb := startFakeBroker(t, func(int) bool { return false })
	_, el := runPublisher(t, fb, 2, 4, 10*time.Second)
	if el > 3*time.Second {
		t.Fatalf("devia terminar logo após os ACKs, demorou %v", el)
	}
}

// drain: sem ACKs, espera até drain após a última publicação e abandona.
func TestDrainAbandonsAfterTimeout(t *testing.T) {
	fb := startFakeBroker(t, func(int) bool { return true }) // nunca confirma
	drain := 1 * time.Second
	lines, el := runPublisher(t, fb, 1, 3, drain)
	emit := 3 * time.Second / 20
	if el < emit+drain || el > emit+drain+2*time.Second {
		t.Fatalf("duração %v fora do esperado (emissão ~%v + drain %v)", el, emit, drain)
	}
	if len(lines) != 3 {
		t.Fatalf("log devia ter as 3 publicações emitidas, obteve %d", len(lines))
	}
}

// Todos os ACKs perdidos: o broker recebeu (e entregaria) a mensagem, mas o
// publicador nunca vê o ACK. O log do publicador tem de ter, mesmo assim,
// uma linha por publicação — e só uma, apesar das retransmissões.
func TestLogWrittenAtEmissionEvenIfAllAcksLost(t *testing.T) {
	fb := startFakeBroker(t, func(int) bool { return true })
	lines, _ := runPublisher(t, fb, 1, 3, 1*time.Second)
	if len(lines) != 3 {
		t.Fatalf("esperadas 3 linhas (uma por emissão original), obteve %d", len(lines))
	}
	fb.mu.Lock()
	defer fb.mu.Unlock()
	retx := false
	for _, n := range fb.got {
		if n > 1 {
			retx = true
		}
	}
	if !retx {
		t.Fatal("esperavam-se retransmissões sem ACK")
	}
}
