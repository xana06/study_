package broker

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"cc-tp2-pl7-g04/pkg/config"
	"cc-tp2-pl7-g04/pkg/protocol"
)

func freePorts(t *testing.T) (tcp, udp int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	u, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	return l.Addr().(*net.TCPAddr).Port, u.LocalAddr().(*net.UDPAddr).Port
}

func startBroker(t *testing.T, evict time.Duration) (ctrl string, data *net.UDPAddr) {
	t.Helper()
	tp, up := freePorts(t)
	cfg := &config.Config{Bind: "127.0.0.1", ControlPort: tp, DataPort: up, Duration: 30 * time.Second, EvictAfter: evict}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); Run(ctx, "b", cfg) }()
	t.Cleanup(func() { cancel(); <-done })
	ctrl = net.JoinHostPort("127.0.0.1", strconv.Itoa(tp))
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("tcp", ctrl); err == nil {
			c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return ctrl, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: up}
}

type fakeSub struct {
	tcp net.Conn
	udp *net.UDPConn
}

func newFakeSub(t *testing.T, ctrl, id, filter string, qos uint8) *fakeSub {
	t.Helper()
	udp, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tcp, err := net.Dial("tcp", ctrl)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { udp.Close(); tcp.Close() })
	call := func(typ uint8, seq uint16, p []byte) {
		if err := protocol.WriteFrame(tcp, protocol.NewHeader(typ, 0, seq, len(p)), p); err != nil {
			t.Fatal(err)
		}
		h, _, err := protocol.ReadFrame(tcp, 2*time.Second)
		if err != nil || h.Flags != protocol.FlagOK {
			t.Fatalf("resposta SubControl: %+v %v", h, err)
		}
	}
	hello, _ := protocol.EncodeHello(protocol.Hello{Role: protocol.RoleSubscriber, ID: id, UDPPort: uint16(udp.LocalAddr().(*net.UDPAddr).Port)})
	call(protocol.TypeHello, 1, hello)
	sp, _ := protocol.EncodeSubscribe(filter, qos)
	call(protocol.TypeSubscribe, 2, sp)
	return &fakeSub{tcp: tcp, udp: udp}
}

// next lê o próximo EventData (ou devolve ok=false ao fim de wait).
func (f *fakeSub) next(t *testing.T, wait time.Duration) (protocol.Header, protocol.Event, *net.UDPAddr, bool) {
	t.Helper()
	buf := make([]byte, 2048)
	f.udp.SetReadDeadline(time.Now().Add(wait))
	n, from, err := f.udp.ReadFromUDP(buf)
	if err != nil {
		return protocol.Header{}, protocol.Event{}, nil, false
	}
	h, ev, err := protocol.DecodeDatagram(buf[:n])
	if err != nil {
		t.Fatal(err)
	}
	return h, ev, from, true
}

func (f *fakeSub) ack(t *testing.T, to *net.UDPAddr, h protocol.Header, id string) {
	t.Helper()
	a, _ := protocol.EncodeAck(h.Seq, id)
	if _, err := f.udp.WriteToUDP(a, to); err != nil {
		t.Fatal(err)
	}
}

func (f *fakeSub) call(t *testing.T, typ uint8, seq uint16, p []byte) {
	t.Helper()
	if err := protocol.WriteFrame(f.tcp, protocol.NewHeader(typ, 0, seq, len(p)), p); err != nil {
		t.Fatal(err)
	}
	h, _, err := protocol.ReadFrame(f.tcp, 2*time.Second)
	if err != nil || h.Flags != protocol.FlagOK {
		t.Fatalf("resposta SubControl inesperada: %+v %v", h, err)
	}
}

func (f *fakeSub) subscribe(t *testing.T, seq uint16, filter string, qos uint8) {
	t.Helper()
	p, err := protocol.EncodeSubscribe(filter, qos)
	if err != nil {
		t.Fatal(err)
	}
	f.call(t, protocol.TypeSubscribe, seq, p)
}

func (f *fakeSub) unsubscribe(t *testing.T, seq uint16, filter string) {
	t.Helper()
	p, err := protocol.EncodeUnsubscribe(filter)
	if err != nil {
		t.Fatal(err)
	}
	f.call(t, protocol.TypeUnsubscribe, seq, p)
}

func publishRaw(t *testing.T, pub *net.UDPConn, data *net.UDPAddr, seq uint16, qos uint8, id string) {
	t.Helper()
	pkt, _ := protocol.EncodeEvent(seq, qos, protocol.Event{Topic: "north/station7/temperature", MessageID: id, Timestamp: 1})
	if _, err := pub.WriteToUDP(pkt, data); err != nil {
		t.Fatal(err)
	}
}

func expectPubAck(t *testing.T, pub *net.UDPConn, seq uint16, id string) {
	t.Helper()
	buf := make([]byte, 2048)
	pub.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, _, err := pub.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("broker não confirmou ao publicador: %v", err)
	}
	h, got, err := protocol.DecodeAck(buf[:n])
	if err != nil || h.Seq != seq || got != id {
		t.Fatalf("ACK ao publicador incorreto: %+v %q %v", h, got, err)
	}
}

func TestHopBySeqQoSMinAndDedup(t *testing.T) {
	ctrl, data := startBroker(t, 30*time.Second)
	a := newFakeSub(t, ctrl, "a", "north/*", 1)                    // qos 1
	b := newFakeSub(t, ctrl, "b", "north/station7/temperature", 2) // qos 2
	pub, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer pub.Close()

	publishRaw(t, pub, data, 777, 2, "p1-0")
	expectPubAck(t, pub, 777, "p1-0")

	// B: qos 2 e SeqNum independente do de A.
	hb, _, fromB, ok := b.next(t, 2*time.Second)
	if !ok || hb.Seq != 0 || hb.Flags != 2 {
		t.Fatalf("B: esperado seq=0 qos=2, obteve ok=%v %+v", ok, hb)
	}
	b.ack(t, fromB, hb, "p1-0")

	// A: perde-se a 1ª cópia (não confirma) -> o broker retransmite com o MESMO SeqNum.
	h1, ev, from, ok := a.next(t, 2*time.Second)
	if !ok || ev.MessageID != "p1-0" {
		t.Fatal("A não recebeu o evento")
	}
	if h1.Seq != 0 {
		t.Fatalf("SeqNum do salto broker->subscritor devia ser próprio (0), obteve %d", h1.Seq)
	}
	if h1.Flags != 1 {
		t.Fatalf("qos efetivo = min(2,1) = 1, obteve %d", h1.Flags)
	}
	h2, _, _, ok := a.next(t, 2*time.Second)
	if !ok || h2.Seq != h1.Seq {
		t.Fatalf("esperada retransmissão com o mesmo SeqNum, obteve ok=%v %+v", ok, h2)
	}
	a.ack(t, from, h2, "p1-0")

	// ACK do broker perdido: o publicador retransmite o mesmo message_id.
	publishRaw(t, pub, data, 777, 2, "p1-0")
	expectPubAck(t, pub, 777, "p1-0") // volta a confirmar...
	if _, _, _, ok := a.next(t, 600*time.Millisecond); ok {
		t.Fatal("...mas não pode reinjetar o duplicado em A")
	}
	if _, _, _, ok := b.next(t, 100*time.Millisecond); ok {
		t.Fatal("...nem em B")
	}

	// Nova publicação: SeqNum seguinte neste salto, independente do do publicador.
	publishRaw(t, pub, data, 778, 1, "p1-1")
	hn, _, fromN, ok := a.next(t, 2*time.Second)
	if !ok || hn.Seq != 1 {
		t.Fatalf("A: esperado seq=1, obteve ok=%v %+v", ok, hn)
	}
	a.ack(t, fromN, hn, "p1-1")
}

func TestEvictAfterClosesTCP(t *testing.T) {
	evict := 1 * time.Second
	ctrl, data := startBroker(t, evict)
	frozen := newFakeSub(t, ctrl, "frozen", "north/*", 1) // nunca confirma (como SIGSTOP)
	pub, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer pub.Close()

	start := time.Now()
	publishRaw(t, pub, data, 1, 1, "p1-0")

	// Drena os datagramas (sem confirmar) até o teste terminar.
	stopDrain := make(chan struct{})
	defer close(stopDrain)
	go func() {
		for {
			select {
			case <-stopDrain:
				return
			default:
				frozen.next(t, 100*time.Millisecond)
			}
		}
	}()
	frozen.tcp.SetReadDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 16)
	_, err := frozen.tcp.Read(buf)
	if ne, isNet := err.(net.Error); err == nil || (isNet && ne.Timeout()) {
		t.Fatalf("o broker devia ter fechado a sessão TCP (err=%v)", err)
	}
	if el := time.Since(start); el < evict || el > evict+2*time.Second {
		t.Fatalf("expulsão fora de tempo: %v (evict_after=%v)", el, evict)
	}
}

// Os 4 cruzamentos de QoS: efetivo = min(publicação, subscrição).
func TestQoSNegotiationMatrix(t *testing.T) {
	for _, c := range []struct{ pub, sub, want uint8 }{{1, 1, 1}, {2, 2, 2}, {2, 1, 1}, {1, 2, 1}} {
		t.Run("pub"+strconv.Itoa(int(c.pub))+"_sub"+strconv.Itoa(int(c.sub)), func(t *testing.T) {
			ctrl, data := startBroker(t, 30*time.Second)
			s := newFakeSub(t, ctrl, "s", "north/station7/temperature", c.sub)
			pub, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			defer pub.Close()
			publishRaw(t, pub, data, 1, c.pub, "p1-0")
			h, _, from, ok := s.next(t, 2*time.Second)
			if !ok {
				t.Fatal("sem entrega")
			}
			if h.Flags != c.want {
				t.Fatalf("pub=%d sub=%d: qos efetivo %d, esperado %d", c.pub, c.sub, h.Flags, c.want)
			}
			s.ack(t, from, h, "p1-0")
		})
	}
}

// Fila de 256 cheia (subscritor congelado, rajada de 300): o broker descarta
// o excedente sem bloquear os outros subscritores, e os descartes não
// consomem SeqNum (a numeração do subscritor lento fica contígua).
func TestFullQueueDropsWithoutBlockingOthersOrBurningSeq(t *testing.T) {
	oldMax, oldWin := MaxQueue, WindowSize
	MaxQueue, WindowSize = 256, 16
	t.Cleanup(func() { MaxQueue, WindowSize = oldMax, oldWin })

	ctrl, data := startBroker(t, 60*time.Second)
	slow := newFakeSub(t, ctrl, "slow", "north/*", 1)
	fast := newFakeSub(t, ctrl, "fast", "north/*", 1)
	pub, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer pub.Close()

	gotFast := make(chan int, 1)
	go func() {
		seen := make(map[uint16]bool, 300)
		for {
			h, ev, from, ok := fast.next(t, 1500*time.Millisecond)
			if !ok {
				gotFast <- len(seen)
				return
			}
			fast.ack(t, from, h, ev.MessageID)
			seen[h.Seq] = true
		}
	}()
	for i := 0; i < 300; i++ {
		publishRaw(t, pub, data, uint16(i), 1, "p1-"+strconv.Itoa(i))
		time.Sleep(time.Millisecond)
	}
	if n := <-gotFast; n != 300 {
		t.Fatalf("o subscritor rápido devia receber 300 em ordem, recebeu %d (bloqueado pelo lento?)", n)
	}

	// O lento descongela: WindowSize em trânsito + MaxQueue na fila = 272,
	// com SeqNum 0..271 contíguos (sem buracos dos pacotes descartados).
	wantTotal := WindowSize + MaxQueue
	seen := make(map[uint16]bool, wantTotal)
	for {
		h, ev, from, ok := slow.next(t, 1500*time.Millisecond)
		if !ok {
			break
		}
		seen[h.Seq] = true
		slow.ack(t, from, h, ev.MessageID)
	}
	if len(seen) != wantTotal {
		t.Fatalf("o lento devia receber %d (%d+%d), recebeu %d", wantTotal, WindowSize, MaxQueue, len(seen))
	}
	for i := 0; i < wantTotal; i++ {
		if !seen[uint16(i)] {
			t.Fatalf("SeqNum não contíguo: falta %d", i)
		}
	}
}

// Expulsão + fan-out + encerramento do broker em simultâneo: sem panic nem
// corridas (corre com -race).
func TestConcurrentEvictFanoutAndShutdown(t *testing.T) {
	for round := 0; round < 5; round++ {
		tp, up := freePorts(t)
		cfg := &config.Config{Bind: "127.0.0.1", ControlPort: tp, DataPort: up, Duration: 700 * time.Millisecond, EvictAfter: 300 * time.Millisecond}
		done := make(chan struct{})
		go func() { defer close(done); Run(context.Background(), "b", cfg) }()
		ctrl := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp))
		for i := 0; i < 100; i++ {
			if c, err := net.Dial("tcp", ctrl); err == nil {
				c.Close()
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		for i := 0; i < 5; i++ { // nunca confirmam: serão expulsos
			newFakeSub(t, ctrl, "s"+strconv.Itoa(i), "north/*", 1)
		}
		pub, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		data := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: up}
		stop := time.After(900 * time.Millisecond)
	loop:
		for i := 0; ; i++ {
			select {
			case <-stop:
				break loop
			default:
				publishRaw(t, pub, data, uint16(i), 1, "m"+strconv.Itoa(i))
				time.Sleep(time.Millisecond)
			}
		}
		pub.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("o broker não terminou")
		}
	}
}


// filtros sobrepostos entregam UMA só cópia, com o QoS mais forte entre os filtros que correspondem, nunca acima do QoS da publicação.
func TestOverlappingFiltersDeliverOnceWithMaxQoS(t *testing.T) {
	ctrl, data := startBroker(t, 30*time.Second)
	s := newFakeSub(t, ctrl, "overlap", "north/*", 1)
	s.subscribe(t, 3, "north/station7/*", 2)
	s.subscribe(t, 4, "north/station7/temperature", 1)

	pub, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer pub.Close()

	// 1) pubQoS=2 com 3 filtros sobrepostos (qos 1, 2, 1) -> 1 cópia com qos=2.
	publishRaw(t, pub, data, 1, 2, "ov-1")
	expectPubAck(t, pub, 1, "ov-1")
	h, ev, from, ok := s.next(t, 2*time.Second)
	if !ok || ev.MessageID != "ov-1" || h.Flags != 2 {
		t.Fatalf("esperada 1 entrega com qos=2, obteve ok=%v h=%+v ev=%+v", ok, h, ev)
	}
	s.ack(t, from, h, ev.MessageID)
	if _, ev2, _, ok := s.next(t, 300*time.Millisecond); ok {
		t.Fatalf("filtros sobrepostos geraram cópia extra: %+v", ev2)
	}

	// 2) pubQoS=1 com os mesmos filtros -> 1 cópia com qos=1 (nunca acima da publicação).
	publishRaw(t, pub, data, 2, 1, "ov-2")
	expectPubAck(t, pub, 2, "ov-2")
	h, ev, from, ok = s.next(t, 2*time.Second)
	if !ok || ev.MessageID != "ov-2" || h.Flags != 1 {
		t.Fatalf("esperada 1 entrega com qos=1, obteve ok=%v h=%+v ev=%+v", ok, h, ev)
	}
	s.ack(t, from, h, ev.MessageID)

	// 3) Remover o filtro qos=2 -> passa a entregar com qos=1 pelos filtros restantes.
	s.unsubscribe(t, 5, "north/station7/*")
	publishRaw(t, pub, data, 3, 2, "ov-3")
	expectPubAck(t, pub, 3, "ov-3")
	h, ev, from, ok = s.next(t, 2*time.Second)
	if !ok || ev.MessageID != "ov-3" || h.Flags != 1 {
		t.Fatalf("após cancelar filtro qos=2, esperado qos=1, obteve ok=%v h=%+v ev=%+v", ok, h, ev)
	}
	s.ack(t, from, h, ev.MessageID)
}

// A fila dinâmica (MaxQueue=4096) absorve bursts acima de 256 sem perder
// mensagens quando um subscritor fica temporariamente parado (< evict_after).
func TestDynamicQueueAbsorbsBurstAbove256(t *testing.T) {
	ctrl, data := startBroker(t, 30*time.Second)
	sub := newFakeSub(t, ctrl, "burst", "north/*", 2)
	pub, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer pub.Close()

	const total = 400
	for i := 0; i < total; i++ {
		publishRaw(t, pub, data, uint16(i), 2, "b-"+strconv.Itoa(i))
		time.Sleep(500 * time.Microsecond)
	}

	seen := make(map[uint16]bool, total)
	for len(seen) < total {
		h, ev, from, ok := sub.next(t, 2*time.Second)
		if !ok {
			t.Fatalf("recebeu apenas %d/%d mensagens do burst", len(seen), total)
		}
		sub.ack(t, from, h, ev.MessageID)
		seen[h.Seq] = true
	}
}


// Selective Repeat (W=64): envia múltiplos pacotes sem esperar ACK, continua a
// fluir quando 1 pacote se perde e retransmite APENAS o pacote perdido.
func TestSelectiveRepeatWindowAndRetransmit(t *testing.T) {
	ctrl, data := startBroker(t, 30*time.Second)
	sub := newFakeSub(t, ctrl, "sr", "north/*", 2)
	pub, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer pub.Close()

	// 1) Publica 10 eventos seguidos: todos devem chegar imediatamente (pipelining).
	for i := 0; i < 10; i++ {
		publishRaw(t, pub, data, uint16(i), 2, "sr-"+strconv.Itoa(i))
	}

	var lostFrom *net.UDPAddr
	var lostHeader protocol.Header
	var lostID string

	received := map[uint16]bool{}
	for len(received) < 10 {
		h, ev, from, ok := sub.next(t, 500*time.Millisecond)
		if !ok {
			t.Fatalf("pipelining falhou: só chegaram %d/10 pacotes antes de qualquer ACK", len(received))
		}
		received[h.Seq] = true
		if h.Seq == 3 {
			// Simula perda do pacote 3 (não envia ACK).
			lostFrom, lostHeader, lostID = from, h, ev.MessageID
			continue
		}
		sub.ack(t, from, h, ev.MessageID)
	}

	// 2) Publica mais 10 eventos enquanto seq=3 continua sem ACK (sem head-of-line blocking).
	for i := 10; i < 20; i++ {
		publishRaw(t, pub, data, uint16(i), 2, "sr-"+strconv.Itoa(i))
	}

	retransmitted := map[uint16]int{}
	for len(received) < 20 || retransmitted[3] == 0 {
		h, ev, from, ok := sub.next(t, 2*time.Second)
		if !ok {
			t.Fatalf("esperava pacotes 10..19 e retransmissão de seq=3 (recebidos=%d, retx3=%d)", len(received), retransmitted[3])
		}
		if received[h.Seq] {
			retransmitted[h.Seq]++
			if h.Seq != 3 {
				t.Fatalf("retransmissão indevida de seq=%d (Go-Back-N em vez de Selective Repeat)", h.Seq)
			}
			if h.Seq == 3 {
				sub.ack(t, lostFrom, lostHeader, lostID)
			}
			continue
		}
		received[h.Seq] = true
		sub.ack(t, from, h, ev.MessageID)
	}

	// 3) Depois de confirmar seq=3, não devem chegar mais retransmissões.
	if h, _, _, ok := sub.next(t, 400*time.Millisecond); ok {
		t.Fatalf("chegou pacote inesperado após todos confirmados: seq=%d", h.Seq)
	}
}

// F2: ao cancelar uma subscrição, eventos já na janela ou na fila de envio
// deixam imediatamente de ser enviados e retransmitidos.
func TestUnsubscribeDropsPendingQueueAndWindow(t *testing.T) {
	ctrl, data := startBroker(t, 30*time.Second)
	sub := newFakeSub(t, ctrl, "unsub_pending", "north/*", 2)
	pub, _ := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	defer pub.Close()

	for i := 0; i < 20; i++ {
		publishRaw(t, pub, data, uint16(i), 2, "up-"+strconv.Itoa(i))
		expectPubAck(t, pub, uint16(i), "up-"+strconv.Itoa(i))
	}

	sub.unsubscribe(t, 3, "north/*")

	// Drena eventuais datagramas que já estivessem no buffer UDP antes do unsubscribe.
	for {
		if _, _, _, ok := sub.next(t, 50*time.Millisecond); !ok {
			break
		}
	}

	// Acima de RTOInitial (200ms): nenhuma retransmissão pode chegar.
	if h, ev, _, ok := sub.next(t, 500*time.Millisecond); ok {
		t.Fatalf("broker retransmitiu após unsubscribe: seq=%d id=%s", h.Seq, ev.MessageID)
	}
}
