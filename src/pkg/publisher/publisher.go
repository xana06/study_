// Package publisher implementa o publicador: sessão SubControl + EventCast.
package publisher

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"cc-tp2-pl7-g04/pkg/config"
	"cc-tp2-pl7-g04/pkg/logger"
	"cc-tp2-pl7-g04/pkg/protocol"
)

// Run: sessão -> start_after -> publicações -> fim.
func Run(ctx context.Context, id string, cfg *config.Config) error {
	log, err := logger.New(cfg.LogPath, id)
	if err != nil {
		return err
	}
	defer log.Close()

	// 1) Sessão SubControl: o broker diz-nos a porta UDP de dados.
	ctrl, err := protocol.DialRetry(ctx, cfg.BrokerControl, protocol.DialRetryInterval, protocol.DialRetryMax)
	if err != nil {
		return fmt.Errorf("publisher: %w", err)
	}
	defer ctrl.Close() // a sessão fica aberta durante toda a execução

	hello, err := protocol.EncodeHello(protocol.Hello{Role: protocol.RolePublisher, ID: id})
	if err != nil {
		return err
	}
	if err := protocol.WriteFrame(ctrl, protocol.NewHeader(protocol.TypeHello, 0, 1, len(hello)), hello); err != nil {
		return fmt.Errorf("publisher: %w", err)
	}
	h, payload, err := protocol.ReadFrame(ctrl, protocol.IOTimeout)
	if err != nil {
		return fmt.Errorf("publisher: resposta: %w", err)
	}
	if h.Type != protocol.TypeResp || h.Flags != protocol.FlagOK {
		return errors.New("publisher: broker recusou a sessão")
	}
	dataPort, err := protocol.DecodeDataPort(payload)
	if err != nil {
		return err
	}
	brokerIP := ctrl.RemoteAddr().(*net.TCPAddr).IP
	dst := &net.UDPAddr{IP: brokerIP, Port: int(dataPort)}

	// 2) start_after conta a partir de a sessão estar estabelecida.
	if !sleep(ctx, cfg.StartAfter) {
		return nil
	}

	// 3) EventCast.
	conn, err := net.DialUDP("udp", nil, dst)
	if err != nil {
		return fmt.Errorf("publisher: %w", err)
	}

	acks := newTracker(conn)
	runCtx, stop := context.WithCancel(ctx)
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); acks.receive() }()
	go func() { defer bg.Done(); acks.retransmitLoop(runCtx) }()
	defer func() {
		stop()
		conn.Close()
		bg.Wait()
	}()

	var n atomic.Uint64 // contador por sessão -> message_id único e SeqNum
	var wg sync.WaitGroup
	for _, spec := range cfg.Publish {
		wg.Add(1)
		go func(spec config.PublishSpec) {
			defer wg.Done()
			publish(ctx, log, id, spec, &n, acks)
		}(spec)
	}
	wg.Wait()

	// 4) drain: depois da última publicação emitida, espera até drain
	// segundos pelos ACKs em falta (retransmitindo); termina logo que
	// estejam todos confirmados e abandona o que sobrar quando expira.
	acks.drain(ctx, cfg.Drain)
	return nil
}

// publish emite as publicações de uma spec ao ritmo configurado. Cada
// publicação é enviada de imediato; a confirmação e a retransmissão são
// tratadas pelo tracker, sem atrasar a cadência.
func publish(ctx context.Context, log *logger.Logger, id string, spec config.PublishSpec, n *atomic.Uint64, acks *tracker) {
	tick := time.NewTicker(time.Second / time.Duration(spec.Rate))
	defer tick.Stop()
	for sent := 0; sent < spec.Count; sent++ {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		k := n.Add(1) - 1
		// message_id: ponta-a-ponta, único por publicação e idêntico nos dois registos.
		msgID := id + "-" + strconv.FormatUint(k, 10)
		ev := protocol.Event{Topic: spec.Topic, MessageID: msgID, Value: 15 + 10*rand.Float64(), Timestamp: time.Now().UnixMilli()}
		seq := uint16(k) // SeqNum salto-a-salto (publicador -> broker); uint16: wraparound natural
		pkt, err := protocol.EncodeEvent(seq, uint8(spec.QoS), ev)
		if err != nil {
			fmt.Fprintln(os.Stderr, "publisher:", err)
			return
		}
		// Regista ANTES de emitir: assim, qualquer entrega que o subscritor
		// venha a registar tem sempre a linha correspondente no log do
		// publicador, mesmo que todos os ACKs se percam. Só o envio original
		// é registado; as retransmissões não.
		if err := log.Record(spec.Topic, msgID); err != nil {
			fmt.Fprintln(os.Stderr, "publisher: log:", err)
		}
		acks.send(pkt, seq, msgID)
	}
}

// tracker guarda os datagramas por confirmar e retransmite-os quando o
// respetivo RTO expira (backoff exponencial, RTOInitial..RTOMax).
type tracker struct {
	conn    *net.UDPConn
	mu      sync.Mutex
	pending map[uint16]*inflight
}

type inflight struct {
	pkt       []byte
	messageID string
	rto       time.Duration
	next      time.Time
}

func newTracker(conn *net.UDPConn) *tracker {
	return &tracker{conn: conn, pending: map[uint16]*inflight{}}
}

func (t *tracker) send(pkt []byte, seq uint16, messageID string) {
	t.mu.Lock()
	t.pending[seq] = &inflight{pkt: pkt, messageID: messageID, rto: protocol.RTOInitial, next: time.Now().Add(protocol.RTOInitial)}
	t.mu.Unlock()
	t.write(pkt)
}

func (t *tracker) write(pkt []byte) {
	if _, err := t.conn.Write(pkt); err != nil && !errors.Is(err, net.ErrClosed) {
		fmt.Fprintln(os.Stderr, "publisher: envio:", err)
	}
}

func (t *tracker) receive() {
	buf := make([]byte, 65535)
	for {
		n, err := t.conn.Read(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue // p.ex. ICMP port unreachable: o broker pode ainda não estar pronto
		}
		h, messageID, err := protocol.DecodeAck(buf[:n])
		if err != nil {
			continue
		}
		t.mu.Lock()
		if p, ok := t.pending[h.Seq]; ok && p.messageID == messageID {
			delete(t.pending, h.Seq)
		}
		t.mu.Unlock()
	}
}

func (t *tracker) retransmitLoop(ctx context.Context) {
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			var due [][]byte
			t.mu.Lock()
			for _, p := range t.pending {
				if now.Before(p.next) {
					continue
				}
				due = append(due, p.pkt)
				p.rto = min(p.rto*2, protocol.RTOMax)
				p.next = now.Add(p.rto)
			}
			t.mu.Unlock()
			for _, pkt := range due {
				t.write(pkt)
			}
		}
	}
}

func (t *tracker) outstanding() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.pending)
}

// drain espera que todos os ACKs cheguem, até maxWait.
func (t *tracker) drain(ctx context.Context, maxWait time.Duration) {
	deadline := time.NewTimer(maxWait)
	defer deadline.Stop()
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for t.outstanding() > 0 {
		select {
		case <-ctx.Done():
			return
		case <-deadline.C:
			fmt.Fprintf(os.Stderr, "publisher: drain expirou com %d publicações por confirmar\n", t.outstanding())
			return
		case <-poll.C:
		}
	}
}

// sleep devolve false se ctx terminou antes.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
