package broker

import (
	"net"
	"net/netip"
	"strings"
	"sync"

	"cc-tp2-pl7-g04/pkg/protocol"
)

// MaxQueue é o teto de segurança da fila dinâmica por destino (subscritor ou peer).
// É var (e não const) para permitir testar o limite sem rajadas de milhares de pacotes.
var MaxQueue = 4096

// WindowSize é o número máximo de datagramas em trânsito (sem ACK) por destino
// no mecanismo Selective Repeat.
var WindowSize = 16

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

// ctrlOp representa uma atualização de subscrição a enviar por TCP a um peer.
// qos == 0 significa TypeUnsubscribe; qos 1 ou 2 significa TypeSubscribe.
type ctrlOp struct {
	filter string
	qos    uint8
}

// filterIndexKey converte um filtro numa chave de índice que permite lookup O(1)
// por slicing de strings (zero alocações): "a/*" -> "a/", "a/b/*" -> "a/b/", "a/b/c" -> "a/b/c".
func filterIndexKey(filter string) string {
	if strings.HasSuffix(filter, "*") {
		return filter[:len(filter)-1]
	}
	return filter
}

func indexKeyToFilter(key string) string {
	if strings.HasSuffix(key, "/") {
		return key + "*"
	}
	return key
}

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

// Subscriber é uma entrada da tabela de estado do broker (subscritor local ou broker peer).
type Subscriber struct {
	ID        string
	Addr      *net.UDPAddr // destino do fan-out: IP da ligação TCP + porta UDP
	key       netip.AddrPort
	isPeer    bool
	preferred bool // só peers: true se esta ligação venceu o desempate por ID

	filters   map[string]uint8 // filtro -> qos pedido por esta entidade (protegido por State.mu)
	announced map[string]uint8 // só peers: filtro -> último qos anunciado a este peer (State.mu)

	// Fila de controlo FIFO para propagação TCP assíncrona (só peers).
	ctrlMu     sync.Mutex
	ctrlOps    []ctrlOp
	ctrlNotify chan struct{}

	// out é a fila dinâmica de dados deste destino; a goroutine sender consome-a.
	out  *deliveryQueue
	done chan struct{}
	kick func() // fecha a sessão TCP SubControl

	seq     uint16      // próximo SeqNum deste salto; só a goroutine sender lhe toca
	acks chan ackEvent // ACKs encaminhados pelo udpLoop para a goroutine sender
}

func (sub *Subscriber) enqueueCtrl(op ctrlOp) {
	sub.ctrlMu.Lock()
	sub.ctrlOps = append(sub.ctrlOps, op)
	sub.ctrlMu.Unlock()
	select {
	case sub.ctrlNotify <- struct{}{}:
	default:
	}
}

func (sub *Subscriber) dequeueCtrl() (ctrlOp, bool) {
	sub.ctrlMu.Lock()
	defer sub.ctrlMu.Unlock()
	if len(sub.ctrlOps) == 0 {
		return ctrlOp{}, false
	}
	op := sub.ctrlOps[0]
	sub.ctrlOps[0] = ctrlOp{}
	sub.ctrlOps = sub.ctrlOps[1:]
	if len(sub.ctrlOps) == 0 && cap(sub.ctrlOps) > 64 {
		sub.ctrlOps = nil
	}
	return op, true
}

// delivery é um evento já validado, a entregar a um destino com o QoS efetivo.
type delivery struct {
	pkt       []byte // datagrama recebido (só leitura)
	messageID string
	qos       uint8 // min(qos da publicação, qos da subscrição)
}

type ackEvent struct {
	seq       uint16
	messageID string
}

type match struct {
	sub *Subscriber
	qos uint8
}

// State protege a tabela com RWMutex: o fan-out (muito frequente) usa RLock,
// o registo e as (des)subscrições (raros) usam Lock.
type State struct {
	mu       sync.RWMutex
	subs     map[*Subscriber]struct{}
	byAddr   map[netip.AddrPort]*Subscriber
	peers    map[string]*Subscriber             // peerID -> *Subscriber ativo
	byFilter map[string]map[*Subscriber]uint8   // índice invertido de 3 níveis O(1)
	seen     *protocol.History                  // eventos já aceites neste salto (limitado)
}

func NewState() *State {
	return &State{
		subs:     map[*Subscriber]struct{}{},
		byAddr:   map[netip.AddrPort]*Subscriber{},
		peers:    map[string]*Subscriber{},
		byFilter: map[string]map[*Subscriber]uint8{},
		seen:     protocol.NewHistory(protocol.HistorySize),
	}
}

// Register regista um subscritor local ainda sem filtros. kick fecha a sua sessão TCP.
func (s *State) Register(id string, addr *net.UDPAddr, kick func()) *Subscriber {
	key, _ := addrKey(addr)
	sub := &Subscriber{
		ID: id, Addr: addr, key: key, filters: map[string]uint8{},
		out: newDeliveryQueue(MaxQueue), done: make(chan struct{}), kick: kick,
		acks: make(chan ackEvent, max(WindowSize*4, 64)),
	}
	s.mu.Lock()
	s.subs[sub] = struct{}{}
	if key.IsValid() {
		s.byAddr[key] = sub
	}
	s.mu.Unlock()
	return sub
}

// RegisterPeer regista um broker vizinho aplicando desempate determinístico.
// Devolve nil se já existir uma ligação preferencial ativa com peerID.
func (s *State) RegisterPeer(peerID string, addr *net.UDPAddr, preferred bool, kick func()) *Subscriber {
	key, _ := addrKey(addr)
	peer := &Subscriber{
		ID: peerID, Addr: addr, key: key, isPeer: true, preferred: preferred,
		filters: map[string]uint8{}, announced: map[string]uint8{},
		ctrlNotify: make(chan struct{}, 1),
		out:        newDeliveryQueue(MaxQueue), done: make(chan struct{}), kick: kick,
		acks: make(chan ackEvent, max(WindowSize*4, 64)),
	}

	var kicked func()
	s.mu.Lock()
	if existing := s.peers[peerID]; existing != nil {
		if existing.preferred && !preferred {
			s.mu.Unlock()
			return nil
		}
		kicked = s.removeLocked(existing)
	}
	s.subs[peer] = struct{}{}
	s.peers[peerID] = peer
	if key.IsValid() {
		s.byAddr[key] = peer
	}
	// Envia snapshot das subscrições atuais de todas as outras origens (split horizon).
	for k, bucket := range s.byFilter {
		var want uint8
		for other, q := range bucket {
			if other != peer && q > want {
				want = q
			}
		}
		if want > 0 {
			f := indexKeyToFilter(k)
			peer.announced[f] = want
			peer.enqueueCtrl(ctrlOp{filter: f, qos: want})
		}
	}
	s.mu.Unlock()

	if kicked != nil {
		kicked()
	}
	return peer
}

// PeerDone devolve o canal done do peer ativo com peerID (ou nil se desligado).
func (s *State) PeerDone(peerID string) <-chan struct{} {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if p := s.peers[peerID]; p != nil {
		return p.done
	}
	return nil
}

// PeerByAddr identifica se um datagrama UDP veio de um broker vizinho (para split horizon).
func (s *State) PeerByAddr(addr *net.UDPAddr) *Subscriber {
	key, ok := addrKey(addr)
	if !ok {
		return nil
	}
	s.mu.RLock()
	sub := s.byAddr[key]
	s.mu.RUnlock()
	if sub != nil && sub.isPeer {
		return sub
	}
	return nil
}

// FirstEvent devolve true só na primeira vez que vê esta transmissão
// (SeqNum do salto + message_id): uma retransmissão (ACK perdido) é
// confirmada mas não reinjetada no fan-out.
func (s *State) FirstEvent(seq uint16, messageID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.seen.Seen(string([]byte{byte(seq >> 8), byte(seq)}) + messageID)
}

// Remove tira o subscritor ou peer da tabela, limpa os seus filtros do índice,
// propaga cancelamentos aos peers restantes e fecha a sessão TCP.
func (s *State) Remove(sub *Subscriber) {
	s.mu.Lock()
	kicked := s.removeLocked(sub)
	s.mu.Unlock()
	if kicked != nil {
		kicked()
	}
}

func (s *State) removeLocked(sub *Subscriber) func() {
	if _, ok := s.subs[sub]; !ok {
		return nil
	}
	delete(s.subs, sub)
	if cur, exists := s.byAddr[sub.key]; exists && cur == sub {
		delete(s.byAddr, sub.key)
	}
	if sub.isPeer && s.peers[sub.ID] == sub {
		delete(s.peers, sub.ID)
	}
	affected := make([]string, 0, len(sub.filters))
	for f := range sub.filters {
		k := filterIndexKey(f)
		if bucket := s.byFilter[k]; bucket != nil {
			delete(bucket, sub)
			if len(bucket) == 0 {
				delete(s.byFilter, k)
			}
		}
		affected = append(affected, f)
	}
	clear(sub.filters)
	close(sub.done)
	for _, f := range affected {
		s.reconcileFilterLocked(f)
	}
	return sub.kick
}

func (s *State) Subscribe(sub *Subscriber, filter string, qos uint8) {
	s.mu.Lock()
	if _, ok := s.subs[sub]; ok {
		sub.filters[filter] = qos
		k := filterIndexKey(filter)
		bucket := s.byFilter[k]
		if bucket == nil {
			bucket = map[*Subscriber]uint8{}
			s.byFilter[k] = bucket
		}
		bucket[sub] = qos
		s.reconcileFilterLocked(filter)
	}
	s.mu.Unlock()
}

func (s *State) Unsubscribe(sub *Subscriber, filter string) {
	s.mu.Lock()
	if _, ok := s.subs[sub]; ok {
		if _, had := sub.filters[filter]; had {
			delete(sub.filters, filter)
			k := filterIndexKey(filter)
			if bucket := s.byFilter[k]; bucket != nil {
				delete(bucket, sub)
				if len(bucket) == 0 {
					delete(s.byFilter, k)
				}
			}
			s.reconcileFilterLocked(filter)
		}
	}
	s.mu.Unlock()
}

// reconcileFilterLocked atualiza todos os peers para o filtro f com split horizon:
// cada peer P recebe o max(qos) de todas as entidades interessadas exceto o próprio P.
func (s *State) reconcileFilterLocked(filter string) {
	if len(s.peers) == 0 {
		return
	}
	bucket := s.byFilter[filterIndexKey(filter)]
	for _, p := range s.peers {
		var want uint8
		for other, q := range bucket {
			if other != p && q > want {
				want = q
			}
		}
		if p.announced[filter] == want {
			continue
		}
		if want == 0 {
			delete(p.announced, filter)
		} else {
			p.announced[filter] = want
		}
		p.enqueueCtrl(ctrlOp{filter: filter, qos: want})
	}
}

// Match devolve em O(1) cada destino interessado no tópico UMA só vez, com o
// maior QoS dentre os seus filtros correspondentes, excluindo exclude (split horizon).
func (s *State) Match(topic string, exclude *Subscriber) []match {
	i1 := strings.IndexByte(topic, '/')
	i2 := strings.LastIndexByte(topic, '/')
	if i1 <= 0 || i2 <= i1 {
		return nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	var res []match
	addBucket := func(bucket map[*Subscriber]uint8) {
		for sub, q := range bucket {
			if sub == exclude {
				continue
			}
			found := false
			for i := range res {
				if res[i].sub == sub {
					if q > res[i].qos {
						res[i].qos = q
					}
					found = true
					break
				}
			}
			if !found {
				res = append(res, match{sub: sub, qos: q})
			}
		}
	}

	// 3 lookups O(1) com slicing de string (zero alocações no heap).
	addBucket(s.byFilter[topic])
	addBucket(s.byFilter[topic[:i2+1]])
	addBucket(s.byFilter[topic[:i1+1]])
	return res
}

// Acknowledge encaminha um ACK vindo de addr em O(1) usando apenas RLock.
func (s *State) Acknowledge(addr *net.UDPAddr, ack protocol.Header, messageID string) {
	key, ok := addrKey(addr)
	if !ok {
		return
	}
	s.mu.RLock()
	sub := s.byAddr[key]
	s.mu.RUnlock()
	if sub == nil {
		return
	}
	select {
	case sub.acks <- ackEvent{seq: ack.Seq, messageID: messageID}:
	default:
	}
}