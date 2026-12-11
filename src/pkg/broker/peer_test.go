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

func startBrokerWithPeers(t *testing.T, id string, tcpPort, udpPort int, evict time.Duration, peers []string) (string, *net.UDPAddr) {
	t.Helper()
	cfg := &config.Config{
		Bind:        "127.0.0.1",
		ControlPort: tcpPort,
		DataPort:    udpPort,
		Duration:    30 * time.Second,
		EvictAfter:  evict,
		Peers:       peers,
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = Run(ctx, id, cfg) }()
	t.Cleanup(func() { cancel(); <-done })

	ctrl := net.JoinHostPort("127.0.0.1", strconv.Itoa(tcpPort))
	for i := 0; i < 100; i++ {
		if c, err := net.Dial("tcp", ctrl); err == nil {
			c.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	return ctrl, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: udpPort}
}

func publishTopic(t *testing.T, pub *net.UDPConn, data *net.UDPAddr, seq uint16, qos uint8, topic, id string) {
	t.Helper()
	pkt, err := protocol.EncodeEvent(seq, qos, protocol.Event{Topic: topic, MessageID: id, Timestamp: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pub.WriteToUDP(pkt, data); err != nil {
		t.Fatal(err)
	}
}

// Fase 4: 3 brokers em linha (b1 — b2 — b3) com peering simétrico.
// Valida desempate determinístico por ID, entrega a 2 saltos e QoS efetivo.
func TestThreeBrokersLineSymmetricPeers(t *testing.T) {
	tp1, up1 := freePorts(t)
	tp2, up2 := freePorts(t)
	tp3, up3 := freePorts(t)

	c1 := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp1))
	c2 := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp2))
	c3 := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp3))

	ctrl1, data1 := startBrokerWithPeers(t, "b1", tp1, up1, 30*time.Second, []string{c2})
	_, _ = startBrokerWithPeers(t, "b2", tp2, up2, 30*time.Second, []string{c1, c3})
	ctrl3, _ := startBrokerWithPeers(t, "b3", tp3, up3, 30*time.Second, []string{c2})
	_ = ctrl1

	// Subscritor em b3 com qos=2; publicação vai entrar em b1 (2 saltos de distância).
	sub3 := newFakeSub(t, ctrl3, "sub3", "north/station7/*", 2)
	time.Sleep(350 * time.Millisecond) // tempo para handshake peer + propagação b3->b2->b1

	pub, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()

	// 1) pubQoS=2 -> chega a sub3 com qos=2 e exatamente 1 cópia.
	publishTopic(t, pub, data1, 1, 2, "north/station7/temperature", "mb-1")
	expectPubAck(t, pub, 1, "mb-1")

	h, ev, from, ok := sub3.next(t, 2*time.Second)
	if !ok || ev.MessageID != "mb-1" || h.Flags != 2 {
		t.Fatalf("sub3 esperava mb-1 com qos=2, obteve ok=%v h=%+v ev=%+v", ok, h, ev)
	}
	sub3.ack(t, from, h, ev.MessageID)
	if _, ev2, _, ok := sub3.next(t, 300*time.Millisecond); ok {
		t.Fatalf("sub3 recebeu cópia duplicada: %+v", ev2)
	}

	// 2) pubQoS=1 -> nunca sobe acima do QoS da publicação.
	publishTopic(t, pub, data1, 2, 1, "north/station7/humidity", "mb-2")
	expectPubAck(t, pub, 2, "mb-2")

	h, ev, from, ok = sub3.next(t, 2*time.Second)
	if !ok || ev.MessageID != "mb-2" || h.Flags != 1 {
		t.Fatalf("sub3 esperava mb-2 com qos=1, obteve ok=%v h=%+v ev=%+v", ok, h, ev)
	}
	sub3.ack(t, from, h, ev.MessageID)
}

// Fase 4: subscrição e cancelamento dinâmicos num broker distante (b3)
// propagam até b1 durante a execução.
func TestThreeBrokersDynamicSubscribeAndUnsubscribe(t *testing.T) {
	tp1, up1 := freePorts(t)
	tp2, up2 := freePorts(t)
	tp3, up3 := freePorts(t)

	c1 := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp1))
	c2 := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp2))
	c3 := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp3))

	_, data1 := startBrokerWithPeers(t, "b1", tp1, up1, 30*time.Second, []string{c2})
	_, _ = startBrokerWithPeers(t, "b2", tp2, up2, 30*time.Second, []string{c1, c3})
	ctrl3, _ := startBrokerWithPeers(t, "b3", tp3, up3, 30*time.Second, []string{c2})

	sub3 := newFakeSub(t, ctrl3, "dyn3", "south/station1/humidity", 1)
	time.Sleep(350 * time.Millisecond)

	pub, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()

	// Antes do subscribe dinâmico em north/*, nada de north chega a sub3.
	publishTopic(t, pub, data1, 1, 2, "north/station7/temperature", "dyn-before")
	expectPubAck(t, pub, 1, "dyn-before")
	if _, ev, _, ok := sub3.next(t, 300*time.Millisecond); ok {
		t.Fatalf("sub3 não devia receber antes do subscribe dinâmico: %+v", ev)
	}

	// Subscrição dinâmica em b3 -> propaga b3 -> b2 -> b1.
	sub3.subscribe(t, 3, "north/*", 2)
	time.Sleep(250 * time.Millisecond)

	publishTopic(t, pub, data1, 2, 2, "north/station7/temperature", "dyn-active")
	expectPubAck(t, pub, 2, "dyn-active")
	h, ev, from, ok := sub3.next(t, 2*time.Second)
	if !ok || ev.MessageID != "dyn-active" || h.Flags != 2 {
		t.Fatalf("sub3 devia receber dyn-active com qos=2, obteve ok=%v h=%+v ev=%+v", ok, h, ev)
	}
	sub3.ack(t, from, h, ev.MessageID)

	// Cancelamento dinâmico em b3 -> propaga unsubscribe até b1.
	sub3.unsubscribe(t, 4, "north/*")
	time.Sleep(250 * time.Millisecond)

	publishTopic(t, pub, data1, 3, 2, "north/station7/temperature", "dyn-after-unsub")
	expectPubAck(t, pub, 3, "dyn-after-unsub")
	if _, ev, _, ok := sub3.next(t, 300*time.Millisecond); ok {
		t.Fatalf("sub3 recebeu após unsubscribe dinâmico: %+v", ev)
	}
}

// Prova de zero flooding e split horizon no plano de dados:
// um peer sem interesse não recebe datagramas UDP, e eventos vindos de um peer
// nunca lhe são devolvidos.
func TestNoFloodingAndSplitHorizon(t *testing.T) {
	tp1, up1 := freePorts(t)
	dummyPeerPort, _ := freePorts(t)
	ctrl1, data1 := startBrokerWithPeers(t, "b", tp1, up1, 30*time.Second, []string{
		net.JoinHostPort("127.0.0.1", strconv.Itoa(dummyPeerPort)),
	})

	// Liga um broker peer simulado a b1.
	peerUDP, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer peerUDP.Close()
	peerTCP, err := net.Dial("tcp", ctrl1)
	if err != nil {
		t.Fatal(err)
	}
	defer peerTCP.Close()

	hello, err := protocol.EncodeHello(protocol.Hello{
		Role:    protocol.RoleBroker,
		ID:      "peer_sim",
		UDPPort: uint16(peerUDP.LocalAddr().(*net.UDPAddr).Port),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteFrame(peerTCP, protocol.NewHeader(protocol.TypeHello, 0, 1, len(hello)), hello); err != nil {
		t.Fatal(err)
	}
	rh, rp, err := protocol.ReadFrame(peerTCP, 2*time.Second)
	if err != nil || rh.Type != protocol.TypeResp || rh.Flags != protocol.FlagOK {
		t.Fatalf("Hello peer recusado: %+v %v", rh, err)
	}
	if _, peerID, err := protocol.DecodeBrokerResp(rp); err != nil || peerID != "b" {
		t.Fatalf("DecodeBrokerResp inesperado: id=%q err=%v", peerID, err)
	}

	pub, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()

	// 1) Sem subscrições no peer -> zero datagramas UDP enviados ao peer (sem flooding).
	publishTopic(t, pub, data1, 1, 2, "south/station1/temperature", "no-flood-1")
	expectPubAck(t, pub, 1, "no-flood-1")

	buf := make([]byte, 2048)
	peerUDP.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, _, err := peerUDP.ReadFromUDP(buf); err == nil {
		t.Fatalf("broker fez flooding para peer sem interesse (%d bytes)", n)
	}

	// 2) Peer anuncia south/* -> passa a receber, mas eventos enviados pelo próprio peer
	//    não lhe voltam atrás (split horizon).
	sp, _ := protocol.EncodeSubscribe("south/*", 2)
	if err := protocol.WriteFrame(peerTCP, protocol.NewHeader(protocol.TypeSubscribe, 0, 2, len(sp)), sp); err != nil {
		t.Fatal(err)
	}
	if rh, _, err := protocol.ReadFrame(peerTCP, 2*time.Second); err != nil || rh.Flags != protocol.FlagOK {
		t.Fatalf("Subscribe do peer falhou: %+v %v", rh, err)
	}

	// Evento publicado a partir do próprio peerUDP -> b1 devolve apenas o ACK, nunca o EventData.
	publishTopic(t, peerUDP, data1, 10, 2, "south/station1/temperature", "sh-1")
	expectPubAck(t, peerUDP, 10, "sh-1")

	peerUDP.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if n, _, err := peerUDP.ReadFromUDP(buf); err == nil {
		t.Fatalf("violação de split horizon: evento voltou ao peer de origem (%d bytes)", n)
	}
}

// Fase 4: um broker só aceita sessões RoleBroker de vizinhos configurados em peer.
func TestRejectUnknownPeer(t *testing.T) {
	ctrl, _ := startBroker(t, 30*time.Second) // sem nenhum peer configurado

	conn, err := net.Dial("tcp", ctrl)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	hello, err := protocol.EncodeHello(protocol.Hello{
		Role:    protocol.RoleBroker,
		ID:      "intruso",
		UDPPort: 9999,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := protocol.WriteFrame(conn, protocol.NewHeader(protocol.TypeHello, 0, 1, len(hello)), hello); err != nil {
		t.Fatal(err)
	}
	rh, _, err := protocol.ReadFrame(conn, 2*time.Second)
	if err != nil {
		t.Fatalf("esperava resposta de erro, obteve err=%v", err)
	}
	if rh.Type != protocol.TypeResp || rh.Flags != protocol.FlagErr {
		t.Fatalf("peer não configurado devia ser recusado com FlagErr, obteve %+v", rh)
	}
}

// startTriangle arranca b1 — b2 — b3 — b1 (cada broker é vizinho dos outros dois).
func startTriangle(t *testing.T) (data1, data2 *net.UDPAddr, ctrl3 string) {
	t.Helper()
	tp1, up1 := freePorts(t)
	tp2, up2 := freePorts(t)
	tp3, up3 := freePorts(t)
	c1 := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp1))
	c2 := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp2))
	c3 := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp3))
	_, data1 = startBrokerWithPeers(t, "b1", tp1, up1, 30*time.Second, []string{c2, c3})
	_, data2 = startBrokerWithPeers(t, "b2", tp2, up2, 30*time.Second, []string{c1, c3})
	ctrl3, _ = startBrokerWithPeers(t, "b3", tp3, up3, 30*time.Second, []string{c1, c2})
	return data1, data2, ctrl3
}

// collect confirma tudo o que chega até haver silêncio durante quiet e conta,
// por message_id, as entregas DISTINTAS (SeqNum distintos no salto broker->sub).
// Uma retransmissão do broker reutiliza o SeqNum e não conta; uma cópia que
// chegue por outro caminho recebe um SeqNum novo e conta.
func (f *fakeSub) collect(t *testing.T, quiet time.Duration) map[string]int {
	t.Helper()
	seqs := map[string]map[uint16]bool{}
	for {
		h, ev, from, ok := f.next(t, quiet)
		if !ok {
			break
		}
		if seqs[ev.MessageID] == nil {
			seqs[ev.MessageID] = map[uint16]bool{}
		}
		seqs[ev.MessageID][h.Seq] = true
		f.ack(t, from, h, ev.MessageID)
	}
	got := map[string]int{}
	for id, s := range seqs {
		got[id] = len(s)
	}
	return got
}

// triangleNoStorm publica em b1 (G1 e G2) com subscritor em b3: cada evento
// chega por b1->b3 e por b1->b2->b3. Uma publicação prévia em b2 dessincroniza
// os SeqNum por salto das duas ligações que chegam a b3 (num triângulo acabado
// de arrancar ambas começam em 0 e a chave antiga SeqNum+message_id coincidiria
// por acaso). A deduplicação por message_id tem de cortar o ciclo: exatamente
// 1 cópia, e nenhuma tempestade de reencaminhamento depois disso.
func triangleNoStorm(t *testing.T) {
	data1, data2, ctrl3 := startTriangle(t)
	sub3 := newFakeSub(t, ctrl3, "sub3", "north/*", 2)
	time.Sleep(500 * time.Millisecond) // handshakes + propagação no triângulo

	pub, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()

	publishTopic(t, pub, data2, 9, 1, "north/station9/temperature", "tri-warm")
	expectPubAck(t, pub, 9, "tri-warm")
	time.Sleep(300 * time.Millisecond)

	publishTopic(t, pub, data1, 1, 1, "north/station7/temperature", "tri-g1")
	expectPubAck(t, pub, 1, "tri-g1")
	publishTopic(t, pub, data1, 2, 2, "north/station7/temperature", "tri-g2")
	expectPubAck(t, pub, 2, "tri-g2")

	got := sub3.collect(t, 1500*time.Millisecond)
	if len(got) != 3 || got["tri-warm"] != 1 || got["tri-g1"] != 1 || got["tri-g2"] != 1 {
		t.Fatalf("triângulo: esperada 1 cópia de cada evento em sub3, obteve %v", got)
	}
}

func TestTriangleDedupByMessageIDStopsStorm(t *testing.T) {
	triangleNoStorm(t)
}

// Modo de comparação TP2_FLOODING=1: sem propagação de subscrições, os dados
// seguem para todos os vizinhos; split horizon + deduplicação por message_id
// mantêm a entrega única mesmo no triângulo.
func TestTriangleFloodingModeDeliversOnce(t *testing.T) {
	t.Setenv("TP2_FLOODING", "1")
	triangleNoStorm(t)
}
