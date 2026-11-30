package subscriber

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cc-tp2-pl7-g04/pkg/logger"
	"cc-tp2-pl7-g04/pkg/protocol"
)

// lostAckRun entrega o mesmo datagrama duas vezes, como faria um broker cujo
// primeiro ACK se perdeu (o teste lê o ACK mas "perde-o"), e devolve as
// linhas de log do subscritor.
func lostAckRun(t *testing.T, qos uint8) []string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sub.log")
	lg, err := logger.New(path, "s1")
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); receive(udp, lg) }()

	brokerSide, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer brokerSide.Close()
	pkt, _ := protocol.EncodeEvent(5, qos, protocol.Event{Topic: "north/s7/temperature", MessageID: "p1-0", Timestamp: 1})
	buf := make([]byte, 2048)
	for i := 0; i < 2; i++ { // original + retransmissão
		if _, err := brokerSide.WriteToUDP(pkt, udp.LocalAddr().(*net.UDPAddr)); err != nil {
			t.Fatal(err)
		}
		brokerSide.SetReadDeadline(time.Now().Add(2 * time.Second))
		n, _, err := brokerSide.ReadFromUDP(buf) // o subscritor TEM de confirmar sempre
		if err != nil {
			t.Fatalf("sem ACK à cópia %d: %v", i+1, err)
		}
		h, id, err := protocol.DecodeAck(buf[:n])
		if err != nil || h.Seq != 5 || id != "p1-0" {
			t.Fatalf("ACK inválido: %+v %q %v", h, id, err)
		}
	}
	udp.Close()
	<-done
	lg.Close()
	b, _ := os.ReadFile(path)
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestQoS1LostAckLogsTwice(t *testing.T) {
	if lines := lostAckRun(t, 1); len(lines) != 2 {
		t.Fatalf("G1 devia registar 2 linhas (duplicado permitido), obteve %d: %v", len(lines), lines)
	}
}

func TestQoS2LostAckLogsOnce(t *testing.T) {
	if lines := lostAckRun(t, 2); len(lines) != 1 {
		t.Fatalf("G2 devia registar 1 linha, obteve %d: %v", len(lines), lines)
	}
}
