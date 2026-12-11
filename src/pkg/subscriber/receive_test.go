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
	active := newFilterSet()
	active.add("north/*")
	done := make(chan struct{})
	go func() { defer close(done); receive(udp, lg, active) }()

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

// Datagrama atrasado (em trânsito) depois de um unsubscribe: o subscritor
// confirma-o (para não prender a janela do broker) mas não o regista.
// Um tópico ainda coberto por outro filtro ativo continua a ser registado.
func TestLateDatagramAfterUnsubscribeIsAckedButNotLogged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub.log")
	lg, err := logger.New(path, "s1")
	if err != nil {
		t.Fatal(err)
	}
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	active := newFilterSet()
	active.add("north/*")
	active.add("south/*")
	active.remove("north/*") // ação "at ... unsubscribe=north/*" já executada
	done := make(chan struct{})
	go func() { defer close(done); receive(udp, lg, active) }()

	brokerSide, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer brokerSide.Close()
	buf := make([]byte, 2048)
	for i, ev := range []protocol.Event{
		{Topic: "north/s7/temperature", MessageID: "late-0", Timestamp: 1}, // cancelado
		{Topic: "south/s1/humidity", MessageID: "live-1", Timestamp: 1},    // ativo
	} {
		for _, qos := range []uint8{1, 2} {
			seq := uint16(10*i) + uint16(qos)
			pkt, _ := protocol.EncodeEvent(seq, qos, ev)
			if _, err := brokerSide.WriteToUDP(pkt, udp.LocalAddr().(*net.UDPAddr)); err != nil {
				t.Fatal(err)
			}
			brokerSide.SetReadDeadline(time.Now().Add(2 * time.Second))
			n, _, err := brokerSide.ReadFromUDP(buf)
			if err != nil {
				t.Fatalf("%s qos=%d: sem ACK (o subscritor tem de confirmar sempre): %v", ev.MessageID, qos, err)
			}
			h, id, err := protocol.DecodeAck(buf[:n])
			if err != nil || h.Seq != seq || id != ev.MessageID {
				t.Fatalf("ACK inválido: %+v %q %v", h, id, err)
			}
		}
	}
	udp.Close()
	<-done
	lg.Close()
	b, _ := os.ReadFile(path)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	// live-1: G1 regista 1 vez; a cópia G2 do mesmo message_id regista mais 1
	// (o histórico G2 só olha para entregas G2). late-0: 0 linhas.
	for _, l := range lines {
		if strings.Contains(l, "late-0") {
			t.Fatalf("tópico cancelado não pode ser registado: %q", l)
		}
	}
	if len(lines) != 2 || !strings.Contains(lines[0], "live-1") {
		t.Fatalf("esperadas 2 linhas de live-1, obteve %d: %v", len(lines), lines)
	}
}

// Commit-before-ACK: se o registo no ficheiro falhar, o subscritor não envia
// ACK para que o broker volte a retransmitir.
func TestCommitBeforeAckNoAckOnLogFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "closed.log")
	lg, err := logger.New(path, "s1")
	if err != nil {
		t.Fatal(err)
	}
	lg.Close() // força erro em log.Record

	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	active := newFilterSet()
	active.add("north/*")
	done := make(chan struct{})
	go func() { defer close(done); receive(udp, lg, active) }()

	brokerSide, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer brokerSide.Close()

	pkt, _ := protocol.EncodeEvent(9, 2, protocol.Event{Topic: "north/s7/temperature", MessageID: "fail-1", Timestamp: 1})
	if _, err := brokerSide.WriteToUDP(pkt, udp.LocalAddr().(*net.UDPAddr)); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2048)
	brokerSide.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	if n, _, err := brokerSide.ReadFromUDP(buf); err == nil {
		t.Fatalf("não devia enviar ACK quando log.Record falha (%d bytes)", n)
	}
	udp.Close()
	<-done
}
