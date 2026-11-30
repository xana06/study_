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

func Run(ctx context.Context, id string, cfg *config.Config) error {
	t0 := time.Now() // duration e at contam desde o arranque do processo
	log, err := logger.New(cfg.LogPath, id)
	if err != nil {
		return err
	}
	defer log.Close()

	ctx, cancel := context.WithTimeout(ctx, cfg.Duration)
	defer cancel()
	subscriptions := newSubscriptions()

	// Socket UDP aberto ANTES da sessão, para o broker saber para onde entregar.
	udp, err := net.ListenUDP("udp", &net.UDPAddr{})
	if err != nil {
		return fmt.Errorf("subscriber: listen udp: %w", err)
	}
	defer udp.Close()
	// Shutdown: fechar o UDP desbloqueia a leitura.
	stop := context.AfterFunc(ctx, func() { udp.Close() })
	defer stop()

	recvDone := make(chan struct{})
	go func() {
		defer close(recvDone)
		receive(udp, log)
	}()

	err = session(ctx, t0, id, cfg, uint16(udp.LocalAddr().(*net.UDPAddr).Port), subscriptions)
	if err != nil && ctx.Err() == nil {
		cancel()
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
func session(ctx context.Context, t0 time.Time, id string, cfg *config.Config, udpPort uint16, subscriptions *subscriptions) error {
	// t0 foi tomado no arranque do processo (antes deste retry): "at" conta daí.
	ctrl, err := protocol.DialRetry(ctx, cfg.BrokerControl, protocol.DialRetryInterval, protocol.DialRetryMax)
	if err != nil {
		return fmt.Errorf("subscriber: %w", err)
	}
	defer ctrl.Close()
	context.AfterFunc(ctx, func() { ctrl.Close() })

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
		if _, err := call(protocol.TypeSubscribe, p); err != nil {
			return fmt.Errorf("subscriber: subscribe %s: %w", s.Filter, err)
		}
		subscriptions.set(s.Filter, uint8(s.QoS))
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
		} else {
			typ = protocol.TypeSubscribe
			p, err = protocol.EncodeSubscribe(a.Filter, uint8(a.QoS))
		}
		if err != nil {
			return err
		}
		if _, err := call(typ, p); err != nil {
			return fmt.Errorf("subscriber: at %v: %w", a.At, err)
		}
		if a.Unsubscribe {
			subscriptions.delete(a.Filter)
		} else {
			subscriptions.set(a.Filter, uint8(a.QoS))
		}
	}

	// Sem mais ações: espera ociosa até o broker fechar a sessão ou ctx acabar.
	_ = ctrl.SetReadDeadline(time.Time{})
	_, _ = io.Copy(io.Discard, ctrl)
	return nil
}

// subscriptions guarda as subscrições ativas deste processo.
type subscriptions struct {
	mu      sync.RWMutex
	filters map[string]uint8
}

func newSubscriptions() *subscriptions {
	return &subscriptions{filters: map[string]uint8{}}
}

func (s *subscriptions) set(filter string, qos uint8) {
	s.mu.Lock()
	s.filters[filter] = qos
	s.mu.Unlock()
}

func (s *subscriptions) delete(filter string) {
	s.mu.Lock()
	delete(s.filters, filter)
	s.mu.Unlock()
}

// receive confirma e regista as entregas. O QoS efetivo vem no cabeçalho:
//   - G1 (qos=1, at-least-once): cada datagrama válido é confirmado e
//     registado, mesmo uma retransmissão causada por um ACK perdido.
//   - G2 (qos=2, exactly-once): confirma sempre, mas só regista a primeira
//     vez que vê cada message_id (histórico limitado a HistorySize).
func receive(udp *net.UDPConn, log *logger.Logger) {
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
		// O ACK ecoa o SeqNum atribuído pelo broker neste salto.
		ack, err := protocol.EncodeAck(h.Seq, ev.MessageID)
		if err != nil {
			fmt.Fprintln(os.Stderr, "subscriber: ACK:", err)
			continue
		}
		if _, err := udp.WriteToUDP(ack, from); err != nil {
			fmt.Fprintln(os.Stderr, "subscriber: ACK:", err)
			continue
		}
		if h.Flags == 2 && seen.Seen(ev.MessageID) {
			continue
		}
		if err := log.Record(ev.Topic, ev.MessageID); err != nil {
			fmt.Fprintln(os.Stderr, "subscriber: log:", err)
		}
	}
}
