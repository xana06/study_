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
	dataPort := uint16(s.udp.LocalAddr().(*net.UDPAddr).Port)
	if err := reply(h.Seq, protocol.FlagOK, protocol.EncodeDataPort(dataPort)); err != nil {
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

// sender envia para o subscritor os eventos enfileirados (stop-and-wait).
// Cada entrega recebe um SeqNum novo deste salto (sub.seq) e o QoS efetivo.
// Se o ACK não chegar em evict_after segundos, o subscritor é expulso.
func (s *Server) sender(sub *Subscriber) {
	defer s.wg.Done()
	for {
		d, ok := sub.out.Dequeue()
		if !ok {
			select {
			case <-sub.out.Notify():
				continue
			case <-sub.done:
				return
			}
		}
		seq := sub.seq
		sub.seq++
		pkt := protocol.RewriteEvent(d.pkt, seq, d.qos)
		ack := s.state.AddPending(sub, seq, d.messageID)
		start := time.Now()
		rto := protocol.RTOInitial
		delivered := false
		for !delivered {
			if _, err := s.udp.WriteToUDP(pkt, sub.Addr); err != nil {
				s.warn("fan-out para %s: %v", sub.Addr, err)
			}
			// A espera nunca ultrapassa o instante de expulsão.
			remaining := s.cfg.EvictAfter - time.Since(start)
			timer := time.NewTimer(min(rto, max(remaining, 0)))
			select {
			case <-ack:
				timer.Stop()
				delivered = true
			case <-timer.C:
				if time.Since(start) >= s.cfg.EvictAfter {
					s.warn("a remover subscritor inativo %s: sem ACK há %v", sub.ID, s.cfg.EvictAfter)
					s.state.Remove(sub) // descarta a fila e fecha o TCP
					return
				}
				rto = min(rto*2, protocol.RTOMax)
			case <-sub.done:
				timer.Stop()
				s.state.RemovePending(sub)
				return
			}
		}
		s.state.RemovePending(sub)
	}
}

// forward faz o fan-out de um evento já validado: uma cópia por subscritor,
// com QoS efetivo = min(QoS da publicação, QoS da subscrição).
func (s *Server) forward(datagram []byte, ev protocol.Event, pubQoS uint8) {
	for _, m := range s.state.Match(ev.Topic, protocol.TopicMatches) {
		if !m.sub.out.Enqueue(delivery{pkt: datagram, messageID: ev.MessageID, qos: min(pubQoS, m.qos)}) {
			s.drops.Add(1) // teto de segurança atingido: descarta sem bloquear
		}
	}
}
