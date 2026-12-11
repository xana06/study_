package broker

import (
	"context"
	"errors"
	"io"
	"net"
	"time"

	"cc-tp2-pl7-g04/pkg/protocol"
)

// handleConn corre numa goroutine dedicada por cliente TCP (SubControl).
func (s *Server) handleConn(ctx context.Context, conn net.Conn) {
	defer s.wg.Done()
	defer conn.Close()
	// Se o broker terminar, fecha a ligação (desbloqueia leituras pendentes).
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	remote := conn.RemoteAddr().String()
	reply := func(seq uint16, flags uint8, p []byte) error {
		return protocol.WriteFrame(conn, protocol.NewHeader(protocol.TypeResp, flags, seq, len(p)), p)
	}

	// 1) A primeira mensagem tem de chegar em 5s e ser um Hello.
	h, payload, err := protocol.ReadFrame(conn, protocol.IOTimeout)
	if err != nil {
		s.warn("%s: %v", remote, err)
		return
	}
	hello, err := protocol.DecodeHello(payload)
	if h.Type != protocol.TypeHello || err != nil {
		s.warn("%s: sessão inválida", remote)
		_ = reply(h.Seq, protocol.FlagErr, nil)
		return
	}

	if hello.Role == protocol.RoleBroker {
		s.handleIncomingPeer(ctx, conn, h.Seq, hello)
		return
	}

	var sub *Subscriber // nil para publicadores
	if hello.Role == protocol.RoleSubscriber {
		tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
		if !ok || hello.UDPPort == 0 {
			_ = reply(h.Seq, protocol.FlagErr, nil)
			return
		}
		sub = s.state.Register(hello.ID, &net.UDPAddr{IP: tcpAddr.IP, Port: int(hello.UDPPort)}, func() { conn.Close() })
		s.wg.Add(1)
		go s.sender(sub)
		defer s.state.Remove(sub) // fecha sub.done e termina o sender
	}

	// A DATA_PORT é a porta UDP onde ESTE broker escuta (chave data_port).
	if err := reply(h.Seq, protocol.FlagOK, protocol.EncodeDataPort(s.dataPort())); err != nil {
		s.warn("%s: %v", remote, err)
		return
	}

	// 2) Sessão: pedidos de (des)subscrição até o cliente fechar a ligação.
	// Espera ociosa sem deadline (timeout 0): uma sessão pode estar horas
	// calada; fica desbloqueada por Close() no shutdown ou no fim do cliente.
	for {
		h, payload, err := protocol.ReadFrame(conn, 0)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) {
				s.warn("%s: %v", remote, err)
			}
			return
		}
		flags := protocol.FlagOK
		if h.Type == protocol.TypeBye {
			_ = reply(h.Seq, protocol.FlagOK, nil)
			return
		}
		if sub == nil {
			flags = protocol.FlagErr // publicadores não subscrevem
		} else {
			switch h.Type {
			case protocol.TypeSubscribe:
				if f, qos, err := protocol.DecodeSubscribe(payload); err == nil {
					s.state.Subscribe(sub, f, qos)
				} else {
					flags = protocol.FlagErr
				}
			case protocol.TypeUnsubscribe:
				if f, err := protocol.DecodeUnsubscribe(payload); err == nil {
					s.state.Unsubscribe(sub, f)
				} else {
					flags = protocol.FlagErr
				}
			default:
				flags = protocol.FlagErr
			}
		}
		if err := reply(h.Seq, flags, nil); err != nil {
			return
		}
	}
}

type inFlight struct {
	seq           uint16
	topic         string
	messageID     string
	pkt           []byte
	sentAt        time.Time
	rto           time.Duration
	nextSend      time.Time
	retransmitted bool
	ackedAfter    int
}

const rtoMin = 20 * time.Millisecond

func (s *Server) evictInactive(sub *Subscriber) {
	if sub.isPeer {
		s.warn("a desligar peer inativo %s: sem ACK há %v", sub.ID, s.cfg.EvictAfter)
	} else {
		s.warn("a remover subscritor inativo %s: sem ACK há %v", sub.ID, s.cfg.EvictAfter)
	}
	s.state.Remove(sub) // descarta a fila e fecha o TCP
}

// oldestSeq devolve o SeqNum mais antigo (sendBase) atualmente em win (aritmética modular).
func oldestSeq(win []inFlight) uint16 {
	base := win[0].seq
	for i := 1; i < len(win); i++ {
		if protocol.SeqDiff(win[i].seq, base) < 0 {
			base = win[i].seq
		}
	}
	return base
}

// sender implementa Selective Repeat estrito [sendBase, sendBase + WindowSize),
// RTO adaptativo (Jacobson/Karels + Karn), fast retransmit (3 ACKs posteriores)
// e filtragem de tópicos já cancelados antes de enviar ou retransmitir.
func (s *Server) sender(sub *Subscriber) {
	defer s.wg.Done()

	win := make([]inFlight, 0, WindowSize)
	var lastProgress time.Time
	var srtt, rttvar time.Duration
	hasRTT := false
	baseRTO := protocol.RTOInitial

	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	canSend := func() bool {
		if len(win) == 0 {
			return true
		}
		return protocol.SeqDiff(sub.seq, oldestSeq(win)) < int16(WindowSize)
	}

	removeAt := func(i int) {
		win[i] = win[len(win)-1]
		win[len(win)-1] = inFlight{}
		win = win[:len(win)-1]
	}

	for {
		// 1) Preenche a janela [sendBase, sendBase + WindowSize) enquanto houver fila.
		for canSend() {
			d, ok := sub.out.Dequeue()
			if !ok {
				break
			}
			// F2: não envia se o destino já cancelou o tópico.
			curQoS := s.state.SubQoS(sub, d.topic)
			if curQoS == 0 {
				continue
			}
			effQoS := min(d.qos, curQoS)
			now := time.Now()
			if len(win) == 0 {
				lastProgress = now
			}
			seq := sub.seq
			sub.seq++
			pkt := protocol.RewriteEvent(d.pkt, seq, effQoS)
			if _, err := s.udp.WriteToUDP(pkt, sub.Addr); err != nil {
				s.warn("fan-out para %s: %v", sub.Addr, err)
			}
			sub.stats.dataSent.Add(1)
			win = append(win, inFlight{
				seq:       seq,
				topic:     d.topic,
				messageID: d.messageID,
				pkt:       pkt,
				sentAt:    now,
				rto:       baseRTO,
				nextSend:  now.Add(baseRTO),
			})
		}

		// 2) Janela vazia: aguarda novos eventos ou fecho da sessão.
		if len(win) == 0 {
			select {
			case <-sub.out.Notify():
				continue
			case <-sub.acks:
				continue
			case <-sub.done:
				return
			}
		}

		// 3) Próximo despertar: mínimo entre o próximo RTO e evict_after.
		now := time.Now()
		evictAt := lastProgress.Add(s.cfg.EvictAfter)
		if !now.Before(evictAt) {
			s.evictInactive(sub)
			return
		}
		wakeAt := evictAt
		for i := range win {
			if win[i].nextSend.Before(wakeAt) {
				wakeAt = win[i].nextSend
			}
		}

		timer.Reset(max(wakeAt.Sub(now), 0))

		var queueNotify <-chan struct{}
		if canSend() {
			queueNotify = sub.out.Notify()
		}

		select {
		case <-sub.done:
			return
		case <-queueNotify:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
		case a := <-sub.acks:
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			matched := false
			ackNow := time.Now()
			for i := range win {
				if protocol.SeqDiff(a.seq, win[i].seq) == 0 && win[i].messageID == a.messageID {
					matched = true
					lastProgress = ackNow
					// Jacobson/Karels + Karn: só atualiza RTT em pacotes não retransmitidos.
					if !win[i].retransmitted {
						sample := ackNow.Sub(win[i].sentAt)
						if !hasRTT {
							srtt = sample
							rttvar = sample / 2
							hasRTT = true
						} else {
							diff := srtt - sample
							if diff < 0 {
								diff = -diff
							}
							rttvar = (3*rttvar + diff) / 4
							srtt = (7*srtt + sample) / 8
						}
						baseRTO = min(max(srtt+4*rttvar, rtoMin), protocol.RTOMax)
					}
					removeAt(i)
					break
				}
			}
			// Fast retransmit: se 3 pacotes posteriores foram confirmados, retransmite já o buraco.
			if matched {
				for i := len(win) - 1; i >= 0; i-- {
					if protocol.SeqDiff(a.seq, win[i].seq) > 0 {
						win[i].ackedAfter++
						if win[i].ackedAfter == 3 {
							if s.state.SubQoS(sub, win[i].topic) == 0 {
								removeAt(i)
								continue
							}
							if _, err := s.udp.WriteToUDP(win[i].pkt, sub.Addr); err != nil {
								s.warn("fast-retransmit para %s: %v", sub.Addr, err)
							}
							sub.stats.dataRetx.Add(1)
							win[i].retransmitted = true
							win[i].nextSend = ackNow.Add(win[i].rto)
						}
					}
				}
			}
		case <-timer.C:
			now = time.Now()
			if !now.Before(lastProgress.Add(s.cfg.EvictAfter)) {
				s.evictInactive(sub)
				return
			}
			// Retransmite APENAS os pacotes cujo RTO expirou (e ainda subscritos).
			timedOut := false
			for i := len(win) - 1; i >= 0; i-- {
				if !now.Before(win[i].nextSend) {
					if s.state.SubQoS(sub, win[i].topic) == 0 {
						removeAt(i)
						continue
					}
					if _, err := s.udp.WriteToUDP(win[i].pkt, sub.Addr); err != nil {
						s.warn("retransmissão para %s: %v", sub.Addr, err)
					}
					sub.stats.dataRetx.Add(1)
					win[i].retransmitted = true
					win[i].ackedAfter = 0
					win[i].rto = min(win[i].rto*2, protocol.RTOMax)
					win[i].nextSend = now.Add(win[i].rto)
					timedOut = true
				}
			}
			// Algoritmo de Karn: backoff também em baseRTO após timeout; volta ao
			// valor estimado assim que um pacote não retransmitido for confirmado.
			if timedOut {
				baseRTO = min(baseRTO*2, protocol.RTOMax)
			}
		}
	}
}

// forward faz o fan-out em O(1) de um evento já validado: uma cópia por destino
// interessado (excluindo origin no caso de um peer), com QoS efetivo = min(pubQoS, subQoS).
func (s *Server) forward(datagram []byte, ev protocol.Event, pubQoS uint8, origin *Subscriber) {
	for _, m := range s.state.Match(ev.Topic, origin) {
		if !m.sub.out.Enqueue(delivery{pkt: datagram, topic: ev.Topic, messageID: ev.MessageID, qos: min(pubQoS, m.qos)}) {
			// Teto de segurança atingido: descarta sem bloquear, mas nunca em silêncio.
			s.drops.Add(1)
			if m.sub.drops.Add(1) == 1 {
				s.warn("fila de %s cheia (%d eventos): a descartar novas publicações para este destino", m.sub.ID, m.sub.out.max)
			}
		}
	}
}
