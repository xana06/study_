package protocol

import "errors"

// ACK payload: [0]len(message_id) message_id...
// O número de sequência do evento viaja no cabeçalho do ACK.
func EncodeAck(seq uint16, messageID string) ([]byte, error) {
	if messageID == "" || len(messageID) > 255 {
		return nil, errors.New("protocol: message_id de ACK inválido")
	}
	payload := append([]byte{byte(len(messageID))}, messageID...)
	b := make([]byte, HeaderLen, HeaderLen+len(payload))
	NewHeader(TypeAck, 0, seq, len(payload)).Marshal(b)
	return append(b, payload...), nil
}

func DecodeAck(d []byte) (Header, string, error) {
	h, err := ParseHeader(d)
	if err != nil {
		return h, "", err
	}
	if h.Type != TypeAck || len(d) != HeaderLen+int(h.PayloadLen) {
		return h, "", errors.New("protocol: ACK malformado")
	}
	p := d[HeaderLen:]
	if len(p) < 1 || len(p) != 1+int(p[0]) || p[0] == 0 {
		return h, "", errors.New("protocol: ACK malformado")
	}
	return h, string(p[1:]), nil
}
