// Package subscriber implementa o subscritor: sessão SubControl (TCP),
// (des)subscrições temporizadas e receção EventCast (UDP).
package subscriber

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"sync"
	"time"

	"cc-tp2-pl7-g04/pkg/config"
	"cc-tp2-pl7-g04/pkg/logger"
	"cc-tp2-pl7-g04/pkg/protocol"
)

// filterSet guarda os filtros atualmente ativos neste subscritor. É partilhado
// entre a sessão SubControl (que o atualiza) e receive() (que o consulta).
type filterSet struct {
	mu      sync.RWMutex
	filters map[string]struct{}
}

func newFilterSet() *filterSet { return &filterSet{filters: map[string]struct{}{}} }

func (fs *filterSet) add(f string) {
	fs.mu.Lock()
	fs.filters[f] = struct{}{}
	fs.mu.Unlock()
}

func (fs *filterSet) remove(f string) {
	fs.mu.Lock()
	delete(fs.filters, f)
	fs.mu.Unlock()
}

// matches indica se algum filtro ativo cobre topic.
func (fs *filterSet) matches(topic string) bool {
	fs.mu.RLock()
	defer fs.mu.RUnlock()
	for f := range fs.filters {
		if protocol.TopicMatches(f, topic) {
			return true
		}
	}
	return false
}

func Run(ctx context.Context, id string, cfg *config.Config) error {
	t0 := time.Now() // duration e at contam desde o arranque do processo
	log, err := logger.New(cfg.LogPath, id)
	if err != nil {
		return err
	}
	defer log.Close()

	ctx, cancel := context.WithTimeout(ctx, cfg.Duration)
	defer cancel()

	// Socket UDP aberto ANTES da sessão, para o broker saber para onde entregar.
	udp, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		return fmt.Errorf("subscriber: listen udp: %w", err)
	}
	defer udp.Close()
	_ = udp.SetReadBuffer(4 << 20)
	_ = udp.SetWriteBuffer(4 << 20)
	stop := context.AfterFunc(ctx, func() { udp.Close() })
	defer stop()

	active := newFilterSet()
	recvDone := make(chan struct{})
	go func() {
		defer close(recvDone)
		receive(udp, log, active)
	}()

	err = session(ctx, t0, id, cfg, uint16(udp.LocalAddr().(*net.UDPAddr).Port), active)
	if err != nil && ctx.Err() == nil {
		cancel()
		udp.Close()
		<-recvDone
		return err
	}
	<-ctx.Done()
	udp.Close()
	<-recvDone
	return nil
}

// session faz o Hello, as subscrições iniciais e as ações "at"; depois fica
// à espera do fim (ou do fecho da sessão pelo broker).
//
// active é atualizado ANTES de cada pedido: um subscribe passa a aceitar
// entregas assim que o broker o aplica, e um unsubscribe deixa logo de
// registar datagramas desse filtro que ainda estejam em trânsito.
func session(ctx context.Context, t0 time.Time, id string, cfg *config.Config, udpPort uint16, active *filterSet) error {
	// t0 foi tomado no arranque do processo (antes deste retry): "at" conta daí.
	ctrl, err := protocol.DialRetry(ctx, cfg.BrokerControl, protocol.DialRetryInterval, protocol.DialRetryMax)
	if err != nil {
		return fmt.Errorf("subscriber: %w", err)
	}
	defer ctrl.Close()
	stop := context.AfterFunc(ctx, func() { ctrl.Close() })
	defer stop()

	var seq uint16
	call := func(typ uint8, payload []byte) ([]byte, error) {
		seq++
		if err := protocol.WriteFrame(ctrl, protocol.NewHeader(typ, 0, seq, len(payload)), payload); err != nil {
			return nil, err
		}
		h, p, err := protocol.ReadFrame(ctrl, protocol.IOTimeout)
		if err != nil {
			return nil, err
		}
		if h.Type != protocol.TypeResp || h.Seq != seq || h.Flags != protocol.FlagOK {
			return nil, errors.New("pedido recusado pelo broker")
		}
		return p, nil
	}

	hello, err := protocol.EncodeHello(protocol.Hello{Role: protocol.RoleSubscriber, ID: id, UDPPort: udpPort})
	if err != nil {
		return err
	}
	if _, err := call(protocol.TypeHello, hello); err != nil {
		return fmt.Errorf("subscriber: hello: %w", err)
	}
	// Resposta do Hello leva a DATA_PORT do broker; o subscritor só recebe
	// (o broker entrega para o nosso socket), por isso não a usa.

	for _, s := range cfg.Subscribe {
		p, err := protocol.EncodeSubscribe(s.Filter, uint8(s.QoS))
		if err != nil {
			return err
		}
		active.add(s.Filter)
		if _, err := call(protocol.TypeSubscribe, p); err != nil {
			return fmt.Errorf("subscriber: subscribe %s: %w", s.Filter, err)
		}
	}

	// Ações "at" por ordem temporal.
	actions := append([]config.AtAction(nil), cfg.At...)
	sort.SliceStable(actions, func(i, j int) bool { return actions[i].At < actions[j].At })
	for _, a := range actions {
		t := time.NewTimer(time.Until(t0.Add(a.At)))
		select {
		case <-ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
		var typ uint8
		var p []byte
		if a.Unsubscribe {
			typ = protocol.TypeUnsubscribe
			p, err = protocol.EncodeUnsubscribe(a.Filter)
			active.remove(a.Filter)
		} else {
			typ = protocol.TypeSubscribe
			p, err = protocol.EncodeSubscribe(a.Filter, uint8(a.QoS))
			active.add(a.Filter)
		}
		if err != nil {
			return err
		}
		if _, err := call(typ, p); err != nil {
			return fmt.Errorf("subscriber: at %v: %w", a.At, err)
		}
	}

	// Sem mais ações: desativa o fecho automático de ctrl para poder enviar TypeBye.
	stop()
	brokerClosed := make(chan struct{})
	go func() {
		defer close(brokerClosed)
		_ = ctrl.SetReadDeadline(time.Time{})
		_, _ = io.Copy(io.Discard, ctrl)
	}()
	select {
	case <-brokerClosed:
	case <-ctx.Done():
		seq++
		_ = protocol.WriteFrame(ctrl, protocol.NewHeader(protocol.TypeBye, 0, seq, 0), nil)
		select {
		case <-brokerClosed:
		case <-time.After(500 * time.Millisecond):
		}
	}
	return nil
}

// receive regista e só depois confirma as entregas (commit-before-ACK):
//   - G1 (qos=1, at-least-once): cada datagrama válido é registado e confirmado,
//     mesmo numa retransmissão causada por um ACK perdido.
//   - G2 (qos=2, exactly-once): regista apenas a primeira vez que vê cada
//     message_id, mas confirma sempre (incluindo duplicados).
//   - Tópico já cancelado (nenhum filtro ativo o cobre, ex.: datagrama em
//     trânsito durante um unsubscribe): confirma, para libertar a janela do
//     broker, mas NÃO regista.
//
// Se log.Record falhar, não envia ACK para que o broker volte a retransmitir.
func receive(udp *net.UDPConn, log *logger.Logger, active *filterSet) {
	buf := make([]byte, 65535)
	seen := protocol.NewHistory(protocol.HistorySize) // só usado por este goroutine
	for {
		n, from, err := udp.ReadFromUDP(buf)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			fmt.Fprintln(os.Stderr, "subscriber: udp:", err)
			continue
		}
		h, ev, err := protocol.DecodeDatagram(buf[:n])
		if err != nil {
			fmt.Fprintln(os.Stderr, "subscriber: datagrama inválido:", err)
			continue
		}
		if active.matches(ev.Topic) && !(h.Flags == 2 && seen.Contains(ev.MessageID)) {
			if err := log.Record(ev.Topic, ev.MessageID); err != nil {
				fmt.Fprintln(os.Stderr, "subscriber: log:", err)
				continue
			}
			if h.Flags == 2 {
				seen.Add(ev.MessageID)
			}
		}
		// O ACK ecoa o SeqNum atribuído pelo broker neste salto.
		ack, err := protocol.EncodeAck(h.Seq, ev.MessageID)
		if err != nil {
			fmt.Fprintln(os.Stderr, "subscriber: ACK:", err)
			continue
		}
		if _, err := udp.WriteToUDP(ack, from); err != nil {
			fmt.Fprintln(os.Stderr, "subscriber: ACK:", err)
		}
	}
}
