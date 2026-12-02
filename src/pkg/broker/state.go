package broker

import (
	"net"
	"net/netip"
	"sync"

	"cc-tp2-pl7-g04/pkg/protocol"
)

// MaxQueue é o teto de segurança da fila dinâmica por destino (subscritor ou peer).
// É var (e não const) para permitir testar o limite sem rajadas de milhares de pacotes.
var MaxQueue = 4096

// deliveryQueue é uma fila FIFO dinâmica com teto de segurança e sinalização
// não-bloqueante para a goroutine sender.
type deliveryQueue struct {
	mu     sync.Mutex
	items  []delivery
	head   int
	max    int
	notify chan struct{}
}

func newDeliveryQueue(max int) *deliveryQueue {
	return &deliveryQueue{max: max, notify: make(chan struct{}, 1)}
}

// Enqueue acrescenta d à fila. Devolve false se o teto de segurança foi atingido.
func (q *deliveryQueue) Enqueue(d delivery) bool {
	q.mu.Lock()
	if len(q.items)-q.head >= q.max {
		q.mu.Unlock()
		return false
	}
	q.items = append(q.items, d)
	q.mu.Unlock()
	select {
	case q.notify <- struct{}{}:
	default:
	}
	return true
}

// Dequeue retira o elemento mais antigo. Devolve ok=false se a fila estiver vazia.
func (q *deliveryQueue) Dequeue() (delivery, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.head >= len(q.items) {
		return delivery{}, false
	}
	d := q.items[q.head]
	q.items[q.head] = delivery{} // liberta referência do []byte para o GC
	q.head++
	if q.head == len(q.items) {
		if cap(q.items) > 512 {
			q.items = nil // devolve memória após um burst grande
		} else {
			q.items = q.items[:0]
		}
		q.head = 0
	} else if q.head >= 64 && q.head*2 >= len(q.items) {
		n := copy(q.items, q.items[q.head:])
		clear(q.items[n:])
		q.items = q.items[:n]
		q.head = 0
	}
	return d, true
}

func (q *deliveryQueue) Notify() <-chan struct{} { return q.notify }

// addrKey normaliza *net.UDPAddr para netip.AddrPort (unmapping IPv4-in-IPv6).
func addrKey(a *net.UDPAddr) (netip.AddrPort, bool) {
	if a == nil {
		return netip.AddrPort{}, false
	}
	ap := a.AddrPort()
	if !ap.IsValid() {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

// Subscriber é uma entrada da tabela de estado do broker.
type Subscriber struct {
	ID      string
	Addr    *net.UDPAddr // destino do fan-out: IP da ligação TCP + porta UDP do cliente
	key     netip.AddrPort
	filters map[string]uint8 // filtro -> qos (protegido por State.mu)

	// out é a fila dinâmica deste subscritor; a goroutine sender consome-a.
	out  *deliveryQueue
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
	mu     sync.RWMutex
	subs   map[*Subscriber]struct{}
	byAddr map[netip.AddrPort]*Subscriber
	seen   *protocol.History // eventos já aceites neste salto (limitado)
}

func NewState() *State {
	return &State{
		subs:   map[*Subscriber]struct{}{},
		byAddr: map[netip.AddrPort]*Subscriber{},
		seen:   protocol.NewHistory(protocol.HistorySize),
	}
}

// Register regista um subscritor ainda sem filtros. kick fecha a sua sessão TCP.
func (s *State) Register(id string, addr *net.UDPAddr, kick func()) *Subscriber {
	key, _ := addrKey(addr)
	sub := &Subscriber{
		ID: id, Addr: addr, key: key, filters: map[string]uint8{},
		out: newDeliveryQueue(MaxQueue), done: make(chan struct{}), kick: kick,
	}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	if key.IsValid() {
		s.byAddr[key] = sub
	}
	s.mu.Unlock()
	return sub
}

// FirstEvent devolve true só na primeira vez que vê esta transmissão
// (SeqNum do salto + message_id): uma retransmissão do publicador (ACK
// perdido) é confirmada mas não reenviada aos subscritores.
func (s *State) FirstEvent(seq uint16, messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.seen.Seen(string([]byte{byte(seq >> 8), byte(seq)}) + messageID)
}

// Remove tira o subscritor da tabela, termina o seu sender (descartando a
// fila) e fecha ativamente a sessão TCP.
func (s *State) Remove(sub *Subscriber) {
	s.mu.Lock()
	_, ok := s.subs[sub]
	if ok {
		delete(s.subs, sub)
		if cur, exists := s.byAddr[sub.key]; exists && cur == sub {
			delete(s.byAddr, sub.key)
		}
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

// Acknowledge aplica um ACK vindo de addr em O(1). Compara o SeqNum com
// aritmética modular (SeqDiff): só diferença 0 confirma.
func (s *State) Acknowledge(addr *net.UDPAddr, ack protocol.Header, messageID string) {
	key, ok := addrKey(addr)
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sub := s.byAddr[key]
	if sub == nil {
		return
	}
	if p := sub.pending; p != nil && protocol.SeqDiff(ack.Seq, p.seq) == 0 && p.messageID == messageID {
		sub.pending = nil
		close(p.done)
	}
}