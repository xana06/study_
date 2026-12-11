package protocol

// History é um conjunto de chaves vistas com capacidade limitada: quando
// enche, a entrada mais antiga é esquecida (buffer circular). Não é seguro
// para uso concorrente; o chamador sincroniza.
type History struct {
	ring []string
	set  map[string]struct{}
	next int
}

// HistorySize é o número de message_id lembrados para deteção de duplicados.
const HistorySize = 10000

func NewHistory(capacity int) *History {
	return &History{ring: make([]string, capacity), set: make(map[string]struct{}, capacity)}
}

// Contains indica se a chave já está no histórico, sem o alterar.
func (h *History) Contains(key string) bool {
	_, ok := h.set[key]
	return ok
}

// Add regista a chave no histórico (esquecendo a mais antiga se cheio).
func (h *History) Add(key string) {
	if _, ok := h.set[key]; ok {
		return
	}
	if old := h.ring[h.next]; old != "" {
		delete(h.set, old)
	}
	h.ring[h.next] = key
	h.set[key] = struct{}{}
	h.next = (h.next + 1) % len(h.ring)
}

// Seen devolve true se a chave já estava no histórico; caso contrário
// regista-a (esquecendo a mais antiga se necessário) e devolve false.
func (h *History) Seen(key string) bool {
	if h.Contains(key) {
		return true
	}
	h.Add(key)
	return false
}

// Len devolve o número de chaves lembradas.
func (h *History) Len() int { return len(h.set) }
