package broker

import (
	"net"
	"sync"

	"cc-tp2-pl7-g04/pkg/protocol"
)

// Subscriber é uma entrada da tabela de estado do broker.
type Subscriber struct {
	ID      string
	Addr    *net.UDPAddr     // destino do fan-out: IP da ligação TCP + porta UDP do cliente
	filters map[string]uint8 // filtro -> qos (protegido por State.mu)

	// out é a fila deste subscritor; a goroutine de envio consome-a. Um
	// subscritor lento só enche a sua fila, nunca bloqueia o leitor UDP.
	out  chan delivery
	done chan struct{}
	kick func() // fecha a sessão TCP SubControl (expulsão)

	seq     uint16      // próximo SeqNum deste salto; só a goroutine sender lhe toca
	pending *pendingAck // ACK aguardado pelo sender (protegido por State.mu)
}

// delivery é um evento já validado, a entregar a um subscritor com o QoS efetivo.
type delivery struct {
	pkt       []byte // datagrama recebido do publicador (só leitura)
	messageID string
	qos       uint8 // min(qos da publicação, qos da subscrição)
}

type pendingAck struct {
	seq       uint16
	messageID string
	done      chan struct{}
}

type match struct {
	sub *Subscriber
	qos uint8
}

// State protege a tabela com RWMutex: o fan-out (muito frequente) usa RLock,
// o registo e as (des)subscrições (raros) usam Lock.
type State struct {
	mu   sync.RWMutex
	subs map[*Subscriber]struct{}
	seen *protocol.History // message_id já aceites do publicador (limitado)
}

func NewState() *State {
	return &State{subs: map[*Subscriber]struct{}{}, seen: protocol.NewHistory(protocol.HistorySize)}
}

// Register regista um subscritor ainda sem filtros. kick fecha a sua sessão TCP.
func (s *State) Register(id string, addr *net.UDPAddr, kick func()) *Subscriber {
	sub := &Subscriber{
		ID: id, Addr: addr, filters: map[string]uint8{},
		out: make(chan delivery, 256), done: make(chan struct{}), kick: kick,
	}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	s.mu.Unlock()
	return sub
}

// FirstEvent devolve true só na primeira vez que vê esta transmissão
// (SeqNum do salto + message_id): uma retransmissão do publicador (ACK
// perdido) é confirmada mas não reenviada aos subscritores.
func (s *State) FirstEvent(seq uint16, messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.seen.Seen(string([]byte{byte(seq), byte(seq >> 8)}) + messageID)
}

// Remove tira o subscritor da tabela, termina o seu sender (descartando a
// fila) e fecha ativamente a sessão TCP.
func (s *State) Remove(sub *Subscriber) {
	s.mu.Lock()
	_, ok := s.subs[sub]
	if ok {
		delete(s.subs, sub)
		close(sub.done)
	}
	s.mu.Unlock()
	if ok && sub.kick != nil {
		sub.kick()
	}
}

func (s *State) Subscribe(sub *Subscriber, filter string, qos uint8) {
	s.mu.Lock()
	sub.filters[filter] = qos
	s.mu.Unlock()
}

func (s *State) Unsubscribe(sub *Subscriber, filter string) {
	s.mu.Lock()
	delete(sub.filters, filter)
	s.mu.Unlock()
}

// Match devolve cada subscritor interessado no tópico UMA só vez, mesmo que
// vários filtros seus correspondam (secção 3.4: uma cópia por subscritor,
// decidida no broker), com o maior QoS dentre os filtros que correspondem.
func (s *State) Match(topic string, matches func(filter, topic string) bool) []match {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var res []match
	for sub := range s.subs {
		var qos uint8
		for f, q := range sub.filters {
			if matches(f, topic) && q > qos {
				qos = q
			}
		}
		if qos > 0 {
			res = append(res, match{sub, qos})
		}
	}
	return res
}

func (s *State) AddPending(sub *Subscriber, seq uint16, messageID string) chan struct{} {
	ack := make(chan struct{})
	s.mu.Lock()
	sub.pending = &pendingAck{seq: seq, messageID: messageID, done: ack}
	s.mu.Unlock()
	return ack
}

func (s *State) RemovePending(sub *Subscriber) {
	s.mu.Lock()
	sub.pending = nil
	s.mu.Unlock()
}

// Acknowledge aplica um ACK vindo de addr. Compara o SeqNum com aritmética
// modular (SeqDiff): só diferença 0 confirma; ACKs de pacotes anteriores
// (diferença < 0, duplicados tardios) ou inexistentes são ignorados.
func (s *State) Acknowledge(addr *net.UDPAddr, ack protocol.Header, messageID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for sub := range s.subs {
		if !sub.Addr.IP.Equal(addr.IP) || sub.Addr.Port != addr.Port {
			continue
		}
		if p := sub.pending; p != nil && protocol.SeqDiff(ack.Seq, p.seq) == 0 && p.messageID == messageID {
			sub.pending = nil
			close(p.done)
		}
		return
	}
}
