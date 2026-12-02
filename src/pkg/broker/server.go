// Package broker implementa o broker: plano de controlo TCP e fan-out UDP.
// O broker NÃO escreve registo (secção 5.2); só avisos no stderr.
package broker

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"

	"cc-tp2-pl7-g04/pkg/config"
	"cc-tp2-pl7-g04/pkg/protocol"
)

type Server struct {
	id    string
	cfg   *config.Config
	state *State
	udp   *net.UDPConn
	wg    sync.WaitGroup
	drops atomic.Uint64
}

func (s *Server) warn(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "broker: "+format+"\n", args...)
}

// Run arranca o broker e bloqueia até ctx terminar ou duration expirar.
// evict_after: segundos sem ACK de um subscritor até ser expulso.
func Run(ctx context.Context, id string, cfg *config.Config) error {
	ctx, cancel := context.WithTimeout(ctx, cfg.Duration)
	defer cancel()

	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.Bind, strconv.Itoa(cfg.ControlPort)))
	if err != nil {
		return fmt.Errorf("broker: listen tcp: %w", err)
	}
	defer ln.Close()

	udpAddr, err := net.ResolveUDPAddr("udp", net.JoinHostPort(cfg.Bind, strconv.Itoa(cfg.DataPort)))
	if err != nil {
		return fmt.Errorf("broker: %w", err)
	}
	udp, err := net.ListenUDP("udp", udpAddr)
	if err != nil {
		return fmt.Errorf("broker: listen udp: %w", err)
	}
	defer udp.Close()

	s := &Server{id: id, cfg: cfg, state: NewState(), udp: udp}

	// Shutdown gracioso: fechar os sockets desbloqueia Accept/ReadFromUDP.
	go func() {
		<-ctx.Done()
		ln.Close()
		udp.Close()
	}()

	s.wg.Add(1)
	go s.udpLoop()

	// Ligações SubControl aos brokers vizinhos configurados (chave peer).
	for _, peerAddr := range cfg.Peers {
		s.wg.Add(1)
		go s.peerDialLoop(ctx, peerAddr)
	}

	// Loop de accept: uma goroutine por cliente de controlo.
	for {
		conn, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				break
			}
			s.warn("accept: %v", err)
			cancel()
			break
		}
		s.wg.Add(1)
		go s.handleConn(ctx, conn)
	}
	s.wg.Wait()
	if n := s.drops.Load(); n > 0 {
		s.warn("%d datagramas descartados (filas cheias)", n)
	}
	return nil
}

// udpLoop é o leitor principal: lê, valida e entrega ao fan-out sem bloquear.
func (s *Server) udpLoop() {
	defer s.wg.Done()
	buf := make([]byte, 65535)
	for {
		n, from, err := s.udp.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.warn("udp: %v", err)
			continue
		}
		// Copia: buf é reutilizado na próxima leitura e os senders usam-no depois.
		pkt := make([]byte, n)
		copy(pkt, buf[:n])
		if len(pkt) >= protocol.HeaderLen && pkt[0] == protocol.TypeAck {
			h, messageID, err := protocol.DecodeAck(pkt)
			if err != nil {
				s.warn("ACK inválido de %s: %v", from, err)
				continue
			}
			s.state.Acknowledge(from, h, messageID)
			continue
		}
		h, ev, err := protocol.DecodeDatagram(pkt)
		if err != nil {
			s.warn("datagrama inválido de %s: %v", from, err)
			continue
		}
		ack, err := protocol.EncodeAck(h.Seq, ev.MessageID)
		if err != nil {
			s.warn("ACK para %s: %v", from, err)
			continue
		}
		if _, err := s.udp.WriteToUDP(ack, from); err != nil {
			s.warn("ACK para %s: %v", from, err)
		}
		if s.state.FirstEvent(h.Seq, ev.MessageID) {
			s.forward(pkt, ev, h.Flags, s.state.PeerByAddr(from))
		}
	}
}
