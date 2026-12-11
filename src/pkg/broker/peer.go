package broker

import (
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"cc-tp2-pl7-g04/pkg/protocol"
)

func (s *Server) dataPort() uint16 {
	return uint16(s.udp.LocalAddr().(*net.UDPAddr).Port)
}

// peerDialLoop mantém uma sessão SubControl com um broker vizinho configurado
// na chave peer, reconectando automaticamente se a ligação cair.
func (s *Server) peerDialLoop(ctx context.Context, peerAddr string) {
	defer s.wg.Done()
	var knownPeerID string
	backoff := protocol.DialRetryInterval

	for {
		if ctx.Err() != nil {
			return
		}
		// Se já existe sessão ativa com este peer (ex.: iniciada por ele), aguarda até fechar.
		if knownPeerID != "" {
			if done := s.state.PeerDone(knownPeerID); done != nil {
				select {
				case <-ctx.Done():
					return
				case <-done:
					backoff = protocol.DialRetryInterval
				}
			}
		}

		dialer := &net.Dialer{Timeout: protocol.IOTimeout}
		if ip := net.ParseIP(s.cfg.Bind); ip != nil && !ip.IsUnspecified() {
			dialer.LocalAddr = &net.TCPAddr{IP: ip}
		}
		conn, err := dialer.DialContext(ctx, "tcp", peerAddr)
		if err != nil {
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
				backoff = min(backoff*2, 2*time.Second)
				continue
			}
		}
		backoff = protocol.DialRetryInterval

		if peerID := s.dialPeerSession(ctx, conn); peerID != "" {
			knownPeerID = peerID
		}

		// Evita busy-loop se o peer fechar imediatamente após o handshake.
		select {
		case <-ctx.Done():
			return
		case <-time.After(200 * time.Millisecond):
		}
	}
}

func (s *Server) dialPeerSession(ctx context.Context, conn net.Conn) string {
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()

	hello, err := protocol.EncodeHello(protocol.Hello{
		Role:    protocol.RoleBroker,
		ID:      s.id,
		UDPPort: s.dataPort(),
	})
	if err != nil {
		return ""
	}
	if err := protocol.WriteFrame(conn, protocol.NewHeader(protocol.TypeHello, 0, 1, len(hello)), hello); err != nil {
		return ""
	}
	h, payload, err := protocol.ReadFrame(conn, protocol.IOTimeout)
	if err != nil || h.Type != protocol.TypeResp || h.Flags != protocol.FlagOK {
		return ""
	}
	peerUDPPort, peerID, err := protocol.DecodeBrokerResp(payload)
	if err != nil || peerUDPPort == 0 || peerID == s.id {
		return ""
	}
	tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok {
		return ""
	}
	udpAddr := &net.UDPAddr{IP: tcpAddr.IP, Port: int(peerUDPPort)}
	s.servePeer(ctx, conn, peerID, udpAddr, true)
	return peerID
}

// isAllowedPeer verifica se remoteIP corresponde a um dos vizinhos configurados
// na chave peer (secção 3.5: sessão apenas com os vizinhos da configuração).
func (s *Server) isAllowedPeer(remoteIP net.IP) bool {
	ra, ok := netip.AddrFromSlice(remoteIP)
	if !ok {
		return false
	}
	ra = ra.Unmap()
	for _, peerAddr := range s.cfg.Peers {
		host, _, err := net.SplitHostPort(peerAddr)
		if err != nil {
			continue
		}
		if a, err := netip.ParseAddr(host); err == nil && a.Unmap() == ra {
			return true
		}
	}
	return false
}

// handleIncomingPeer trata uma ligação SubControl recebida de outro broker.
func (s *Server) handleIncomingPeer(ctx context.Context, conn net.Conn, helloSeq uint16, hello protocol.Hello) {
	tcpAddr, ok := conn.RemoteAddr().(*net.TCPAddr)
	if !ok || hello.UDPPort == 0 || hello.ID == s.id || !s.isAllowedPeer(tcpAddr.IP) {
		if ok && !s.isAllowedPeer(tcpAddr.IP) {
			s.warn("peer não configurado recusado: %s (%s)", hello.ID, tcpAddr.IP)
		}
		_ = protocol.WriteFrame(conn, protocol.NewHeader(protocol.TypeResp, protocol.FlagErr, helloSeq, 0), nil)
		return
	}
	resp, err := protocol.EncodeBrokerResp(s.dataPort(), s.id)
	if err != nil {
		_ = protocol.WriteFrame(conn, protocol.NewHeader(protocol.TypeResp, protocol.FlagErr, helloSeq, 0), nil)
		return
	}
	if err := protocol.WriteFrame(conn, protocol.NewHeader(protocol.TypeResp, protocol.FlagOK, helloSeq, len(resp)), resp); err != nil {
		return
	}
	udpAddr := &net.UDPAddr{IP: tcpAddr.IP, Port: int(hello.UDPPort)}
	s.servePeer(ctx, conn, hello.ID, udpAddr, false)
}

// servePeer gere a sessão bidirecional SubControl com um broker vizinho:
// uma goroutine dedicada envia subscrições propagadas; o loop principal lê
// pedidos e respostas do vizinho sem deadlock.
func (s *Server) servePeer(ctx context.Context, conn net.Conn, peerID string, udpAddr *net.UDPAddr, initiatorIsMe bool) {
	preferred := (initiatorIsMe && s.id < peerID) || (!initiatorIsMe && peerID < s.id)
	stats := s.peerStatsFor(peerID)
	stats.ctrlSent.Add(1) // handshake: 1 frame enviado (Hello ou Resp)...
	stats.ctrlRecv.Add(1) // ...e 1 recebido
	peer := s.state.RegisterPeer(peerID, udpAddr, preferred, func() { conn.Close() }, stats)
	if peer == nil {
		return // já existe ligação preferencial ativa com este peer
	}

	s.wg.Add(1)
	go s.sender(peer)

	var writeMu sync.Mutex
	var outSeq atomic.Uint32
	writeFrame := func(h protocol.Header, payload []byte) error {
		writeMu.Lock()
		defer writeMu.Unlock()
		if err := protocol.WriteFrame(conn, h, payload); err != nil {
			return err
		}
		stats.ctrlSent.Add(1)
		return nil
	}

	writeDone := make(chan struct{})
	go func() {
		defer close(writeDone)
		for {
			op, ok := peer.dequeueCtrl()
			if !ok {
				select {
				case <-peer.ctrlNotify:
					continue
				case <-peer.done:
					return
				}
			}
			seq := uint16(outSeq.Add(1))
			var typ uint8
			var p []byte
			var err error
			if op.qos == 0 {
				typ = protocol.TypeUnsubscribe
				p, err = protocol.EncodeUnsubscribe(op.filter)
			} else {
				typ = protocol.TypeSubscribe
				p, err = protocol.EncodeSubscribe(op.filter, op.qos)
			}
			if err != nil {
				continue
			}
			if err := writeFrame(protocol.NewHeader(typ, 0, seq, len(p)), p); err != nil {
				conn.Close()
				return
			}
		}
	}()

	defer func() {
		s.state.Remove(peer)
		<-writeDone
	}()

	for {
		h, payload, err := protocol.ReadFrame(conn, 0)
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, net.ErrClosed) && ctx.Err() == nil {
				s.warn("peer %s: %v", peerID, err)
			}
			return
		}
		stats.ctrlRecv.Add(1)
		switch h.Type {
		case protocol.TypeResp:
			if h.Flags != protocol.FlagOK {
				s.warn("peer %s recusou pedido seq=%d", peerID, h.Seq)
			}
		case protocol.TypeSubscribe:
			flags := protocol.FlagOK
			if f, qos, err := protocol.DecodeSubscribe(payload); err == nil {
				s.state.Subscribe(peer, f, qos)
			} else {
				flags = protocol.FlagErr
			}
			if err := writeFrame(protocol.NewHeader(protocol.TypeResp, flags, h.Seq, 0), nil); err != nil {
				return
			}
		case protocol.TypeUnsubscribe:
			flags := protocol.FlagOK
			if f, err := protocol.DecodeUnsubscribe(payload); err == nil {
				s.state.Unsubscribe(peer, f)
			} else {
				flags = protocol.FlagErr
			}
			if err := writeFrame(protocol.NewHeader(protocol.TypeResp, flags, h.Seq, 0), nil); err != nil {
				return
			}
		case protocol.TypeBye:
			if err := writeFrame(protocol.NewHeader(protocol.TypeResp, protocol.FlagOK, h.Seq, 0), nil); err != nil {
				return
			}
			return

		default:
			if err := writeFrame(protocol.NewHeader(protocol.TypeResp, protocol.FlagErr, h.Seq, 0), nil); err != nil {
				return
			}
		}
	}
}
