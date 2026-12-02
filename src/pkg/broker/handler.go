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
	seq       uint16
	messageID string
	pkt       []byte
	rto       time.Duration
	nextSend  time.Time
}

func (s *Server) evictInactive(sub *Subscriber) {
	if sub.isPeer {
		s.warn("a desligar peer inativo %s: sem ACK há %v", sub.ID, s.cfg.EvictAfter)
	} else {
		s.warn("a remover subscritor inativo %s: sem ACK há %v", sub.ID, s.cfg.EvictAfter)
	}
	s.state.Remove(sub) // descarta a fila e fecha o TCP
}

// sender envia os eventos enfileirados com Selective Repeat (janela deslizante
// de WindowSize datagramas em trânsito). Apenas os pacotes cujo RTO expira são
// retransmitidos. Se nada for confirmado durante evict_after havendo pacotes
// em trânsito, o destino é removido e a sessão TCP é fechada.
func (s *Server) sender(sub *Subscriber) {
	defer s.wg.Done()

	win := make([]inFlight, 0, WindowSize)
	var lastProgress time.Time
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	for {
		// 1) Preenche a janela até WindowSize enquanto houver mensagens na fila.
		for len(win) < WindowSize {
			d, ok := sub.out.Dequeue()
			if !ok {
				break
			}
			now := time.Now()
			if len(win) == 0 {
				lastProgress = now
			}
			seq := sub.seq
			sub.seq++
			pkt := protocol.RewriteEvent(d.pkt, seq, d.qos)
			if _, err := s.udp.WriteToUDP(pkt, sub.Addr); err != nil {
				s.warn("fan-out para %s: %v", sub.Addr, err)
			}
			win = append(win, inFlight{
				seq:       seq,
				messageID: d.messageID,
				pkt:       pkt,
				rto:       protocol.RTOInitial,
				nextSend:  now.Add(protocol.RTOInitial),
			})
		}

		// 2) Janela vazia: aguarda novos eventos ou fecho da sessão.
		if len(win) == 0 {
			select {
			case <-sub.out.Notify():
				continue
			case <-sub.acks:
				continue // descarta ACKs tardios/duplicados
			case <-sub.done:
				return
			}
		}

		// 3) Próximo instante de despertar: mínimo entre o próximo RTO e evict_after.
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

		// Só escuta a fila quando há espaço livre na janela.
		var queueNotify <-chan struct{}
		if len(win) < WindowSize {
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
			// Remove apenas o pacote confirmado (Selective Repeat).
			for i := range win {
				if protocol.SeqDiff(a.seq, win[i].seq) == 0 && win[i].messageID == a.messageID {
					lastProgress = time.Now()
					win[i] = win[len(win)-1]
					win[len(win)-1] = inFlight{} // liberta []byte para o GC
					win = win[:len(win)-1]
					break
				}
			}
		case <-timer.C:
			now = time.Now()
			if !now.Before(lastProgress.Add(s.cfg.EvictAfter)) {
				s.evictInactive(sub)
				return
			}
			// Retransmite APENAS os pacotes cujo RTO expirou.
			for i := range win {
				if !now.Before(win[i].nextSend) {
					if _, err := s.udp.WriteToUDP(win[i].pkt, sub.Addr); err != nil {
						s.warn("retransmissão para %s: %v", sub.Addr, err)
					}
					win[i].rto = min(win[i].rto*2, protocol.RTOMax)
					win[i].nextSend = now.Add(win[i].rto)
				}
			}
		}
	}
}

// forward faz o fan-out em O(1) de um evento já validado: uma cópia por destino
// interessado (excluindo origin no caso de um peer), com QoS efetivo = min(pubQoS, subQoS).
func (s *Server) forward(datagram []byte, ev protocol.Event, pubQoS uint8, origin *Subscriber) {
	for _, m := range s.state.Match(ev.Topic, origin) {
		if !m.sub.out.Enqueue(delivery{pkt: datagram, messageID: ev.MessageID, qos: min(pubQoS, m.qos)}) {
			s.drops.Add(1) // teto de segurança atingido: descarta sem bloquear
		}
	}
}
