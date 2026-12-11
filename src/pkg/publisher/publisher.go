// Package publisher implementa o publicador: sessão SubControl + EventCast.
package publisher

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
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

const pubRTOMin = 20 * time.Millisecond

// newSessionID devolve um identificador curto (8 hex) desta execução. Entra no
// message_id ("<id>-<sessão>-<n>") para que reiniciar um publicador com o mesmo
// --id não repita message_id ainda presentes nos históricos de deduplicação.
func newSessionID() string {
	var b [4]byte
	if _, err := crand.Read(b[:]); err != nil {
		return strconv.FormatInt(time.Now().UnixNano()&0xffffffff, 16)
	}
	return hex.EncodeToString(b[:])
}

// Run: socket UDP -> sessão SubControl -> start_after -> publicações -> drain -> Bye.
func Run(ctx context.Context, id string, cfg *config.Config) error {
	log, err := logger.New(cfg.LogPath, id)
	if err != nil {
		return err
	}
	defer log.Close()

	// Abre socket UDP antes do Hello para registar a porta de dados no broker (§3.1).
	udp, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		return fmt.Errorf("publisher: listen udp: %w", err)
	}
	defer udp.Close()
	_ = udp.SetReadBuffer(4 << 20)
	_ = udp.SetWriteBuffer(4 << 20)
	localUDPPort := uint16(udp.LocalAddr().(*net.UDPAddr).Port)

	// 1) Sessão SubControl: regista o publicador e recebe a porta UDP de dados do broker.
	ctrl, err := protocol.DialRetry(ctx, cfg.BrokerControl, protocol.DialRetryInterval, protocol.DialRetryMax)
	if err != nil {
		return fmt.Errorf("publisher: %w", err)
	}
	defer ctrl.Close()

	hello, err := protocol.EncodeHello(protocol.Hello{Role: protocol.RolePublisher, ID: id, UDPPort: localUDPPort})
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
		sendBye(ctrl, 2)
		return nil
	}

	// 3) EventCast.
	acks := newTracker(udp, dst)
	runCtx, stop := context.WithCancel(ctx)
	var bg sync.WaitGroup
	bg.Add(2)
	go func() { defer bg.Done(); acks.receive() }()
	go func() { defer bg.Done(); acks.retransmitLoop(runCtx) }()

	var n atomic.Uint64
	session := newSessionID()
	var wg sync.WaitGroup
	errCh := make(chan error, len(cfg.Publish))
	for _, spec := range cfg.Publish {
		wg.Add(1)
		go func(spec config.PublishSpec) {
			defer wg.Done()
			if err := publish(runCtx, log, id+"-"+session, spec, &n, acks); err != nil {
				errCh <- err
				stop()
			}
		}(spec)
	}
	wg.Wait()
	close(errCh)
	pubErr := <-errCh

	if pubErr == nil {
		// 4) drain: aguarda até drain segundos pelos ACKs em falta.
		acks.drain(ctx, cfg.Drain)
	}

	stop()
	udp.Close()
	bg.Wait()

	// 5) Terminação ordenada da sessão SubControl (§3.1).
	sendBye(ctrl, 2)
	return pubErr
}

func sendBye(ctrl net.Conn, seq uint16) {
	if err := protocol.WriteFrame(ctrl, protocol.NewHeader(protocol.TypeBye, 0, seq, 0), nil); err == nil {
		_, _, _ = protocol.ReadFrame(ctrl, time.Second)
	}
}

// prefix é "<id>-<sessão>"; cada message_id é "<prefix>-<n>" (sem espaços).
func publish(ctx context.Context, log *logger.Logger, prefix string, spec config.PublishSpec, n *atomic.Uint64, acks *tracker) error {
	interval := time.Duration(float64(time.Second) / spec.Rate)
	if interval <= 0 {
		interval = time.Nanosecond
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for sent := 0; sent < spec.Count; sent++ {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		k := n.Add(1) - 1
		msgID := prefix + "-" + strconv.FormatUint(k, 10)
		ev := protocol.Event{Topic: spec.Topic, MessageID: msgID, Value: 15 + 10*rand.Float64(), Timestamp: time.Now().UnixMilli()}
		seq := uint16(k)
		pkt, err := protocol.EncodeEvent(seq, uint8(spec.QoS), ev)
		if err != nil {
			return fmt.Errorf("publisher: %w", err)
		}
		if err := log.Record(spec.Topic, msgID); err != nil {
			return fmt.Errorf("publisher: log: %w", err)
		}
		acks.send(pkt, seq, msgID)
	}
	return nil
}

type ackKey struct {
	seq       uint16
	messageID string
}

type tracker struct {
	conn    *net.UDPConn
	dst     *net.UDPAddr
	mu      sync.Mutex
	pending map[ackKey]*inflight
	hasRTT  bool
	srtt    time.Duration
	rttvar  time.Duration
	baseRTO time.Duration
}

type inflight struct {
	pkt           []byte
	sentAt        time.Time
	rto           time.Duration
	next          time.Time
	retransmitted bool
}

func newTracker(conn *net.UDPConn, dst *net.UDPAddr) *tracker {
	return &tracker{conn: conn, dst: dst, pending: map[ackKey]*inflight{}, baseRTO: protocol.RTOInitial}
}

func (t *tracker) send(pkt []byte, seq uint16, messageID string) {
	now := time.Now()
	t.mu.Lock()
	rto := t.baseRTO
	t.pending[ackKey{seq: seq, messageID: messageID}] = &inflight{
		pkt: pkt, sentAt: now, rto: rto, next: now.Add(rto),
	}
	t.mu.Unlock()
	t.write(pkt)
}

func (t *tracker) write(pkt []byte) {
	if _, err := t.conn.WriteToUDP(pkt, t.dst); err != nil && !errors.Is(err, net.ErrClosed) {
		fmt.Fprintln(os.Stderr, "publisher: envio:", err)
	}
}

func (t *tracker) receive() {
	buf := make([]byte, 65535)
	for {
		n, _, err := t.conn.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		h, messageID, err := protocol.DecodeAck(buf[:n])
		if err != nil {
			continue
		}
		ackNow := time.Now()
		k := ackKey{seq: h.Seq, messageID: messageID}
		t.mu.Lock()
		if p, ok := t.pending[k]; ok {
			if !p.retransmitted {
				sample := ackNow.Sub(p.sentAt)
				if !t.hasRTT {
					t.srtt = sample
					t.rttvar = sample / 2
					t.hasRTT = true
				} else {
					diff := t.srtt - sample
					if diff < 0 {
						diff = -diff
					}
					t.rttvar = (3*t.rttvar + diff) / 4
					t.srtt = (7*t.srtt + sample) / 8
				}
				t.baseRTO = min(max(t.srtt+4*t.rttvar, pubRTOMin), protocol.RTOMax)
			}
			delete(t.pending, k)
		}
		t.mu.Unlock()
	}
}

func (t *tracker) retransmitLoop(ctx context.Context) {
	tick := time.NewTicker(10 * time.Millisecond)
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
				p.retransmitted = true
				p.rto = min(p.rto*2, protocol.RTOMax)
				p.next = now.Add(p.rto)
			}
			if len(due) > 0 {
				t.baseRTO = min(t.baseRTO*2, protocol.RTOMax)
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
