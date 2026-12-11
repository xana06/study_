package protocol

import (
	"encoding/binary"
	"errors"
	"math"
)

// Event é uma publicação. O MessageID identifica-a de ponta a ponta e viaja
// inalterado de publicador para broker(s) para subscritor.
type Event struct {
	Topic     string
	MessageID string
	Value     float64
	Timestamp int64 // Unix ms
}

// Payload EventCast:
//   [0]len(topico) topico | [1]len(message_id) message_id | 8B float64 | 8B int64 ms

// O campo Flags do cabeçalho de um EventData transporta o QoS efetivo da
// entrega neste salto (1 = G1 at-least-once, 2 = G2 exactly-once).

// EncodeEvent devolve o datagrama completo (cabeçalho + payload).
func EncodeEvent(seq uint16, qos uint8, ev Event) ([]byte, error) {
	if qos != 1 && qos != 2 {
		return nil, errors.New("protocol: qos inválido")
	}
	if !ValidTopic(ev.Topic) {
		return nil, errors.New("protocol: tópico inválido")
	}
	if ev.MessageID == "" || len(ev.MessageID) > 255 {
		return nil, errors.New("protocol: message_id inválido")
	}
	plen := 1 + len(ev.Topic) + 1 + len(ev.MessageID) + 16
	if plen > MaxPayload {
		return nil, errors.New("protocol: evento demasiado grande")
	}
	b := make([]byte, HeaderLen, HeaderLen+plen)
	NewHeader(TypeEventData, qos, seq, plen).Marshal(b)
	b = append(b, byte(len(ev.Topic)))
	b = append(b, ev.Topic...)
	b = append(b, byte(len(ev.MessageID)))
	b = append(b, ev.MessageID...)
	b = binary.BigEndian.AppendUint64(b, math.Float64bits(ev.Value))
	b = binary.BigEndian.AppendUint64(b, uint64(ev.Timestamp))
	return b, nil
}

// DecodeDatagram valida um datagrama UDP inteiro e extrai o evento.
func DecodeDatagram(d []byte) (Header, Event, error) {
	h, err := ParseHeader(d)
	if err != nil {
		return h, Event{}, err
	}

	if h.Type != TypeEventData {
		return h, Event{}, errors.New("protocol: tipo inesperado")
	}
	if h.Flags != 1 && h.Flags != 2 {
		return h, Event{}, errors.New("protocol: qos inválido")
	}
	// UDP preserva fronteiras: o tamanho tem de bater certo.
	if len(d) != HeaderLen+int(h.PayloadLen) {
		return h, Event{}, errors.New("protocol: PayloadLen inconsistente")
	}
	p := d[HeaderLen:]
	bad := errors.New("protocol: payload malformado")
	if len(p) < 1 || p[0] == 0 || len(p) < 1+int(p[0])+1 {
		return h, Event{}, bad
	}
	tl := int(p[0])
	topic := string(p[1 : 1+tl])
	rest := p[1+tl:]
	ml := int(rest[0])
	if ml == 0 || len(rest) != 1+ml+16 {
		return h, Event{}, bad
	}
	if !ValidTopic(topic) {
		return h, Event{}, errors.New("protocol: tópico inválido")
	}
	num := rest[1+ml:]
	return h, Event{
		Topic:     topic,
		MessageID: string(rest[1 : 1+ml]),
		Value:     math.Float64frombits(binary.BigEndian.Uint64(num)),
		Timestamp: int64(binary.BigEndian.Uint64(num[8:])),
	}, nil
}

// RewriteEvent devolve uma cópia do datagrama com novo SeqNum e QoS. É assim
// que o broker atribui a cada subscritor um SeqNum próprio (salto-a-salto),
// deixando o message_id (payload) inalterado.
func RewriteEvent(d []byte, seq uint16, qos uint8) []byte {
	out := make([]byte, len(d))
	copy(out, d)
	out[1] = qos
	binary.BigEndian.PutUint16(out[2:4], seq)
	return out
}
