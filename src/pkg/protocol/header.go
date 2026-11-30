// Package protocol implementa a serialização binária (Big-Endian, byte a byte)
// dos protocolos SubControl (TCP) e EventCast (UDP).
package protocol

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"time"
)

const (
	HeaderLen  = 8
	MagicByte  = 0x54
	MaxPayload = 2048 // proteção contra payloads abusivos (DoS)

	IOTimeout = 5 * time.Second

	// Retransmissão do EventCast, confirmada salto a salto:
	//   - publicador -> broker: pipelining sem janela, um temporizador por
	//     datagrama; só se retransmite o que não foi confirmado.
	//   - broker -> subscritor: stop-and-wait independente por subscritor
	//     (um datagrama em trânsito; fila, SeqNum e RTO próprios).
	// Os dois saltos usam o mesmo backoff exponencial (RTOInitial..RTOMax).
	// Os valores são deliberadamente centralizados para permitir ajustar o
	// protocolo sem alterar publisher, broker ou subscriber.
	RTOInitial = 200 * time.Millisecond
	RTOMax     = 2 * time.Second
)

// Tipos de mensagem.
const (
	TypeResp      uint8 = 0x02 // resposta SubControl
	TypeEventData uint8 = 0x03 // EventCast (os tipos 0x01/0x04/0x05 estão em control.go)
	TypeAck       uint8 = 0x06 // confirmação de um EventCast
)

// Flags da resposta SubControl.
const (
	FlagOK  uint8 = 0x00
	FlagErr uint8 = 0x01
)

// Header: [0]Type [1]Flags [2:4]Seq [4:6]PayloadLen [6]Magic [7]Reserved.
type Header struct {
	Type       uint8
	Flags      uint8
	Seq        uint16
	PayloadLen uint16
	Magic      uint8
	Reserved   uint8
}

// Marshal escreve o cabeçalho em b (len(b) >= HeaderLen).
func (h Header) Marshal(b []byte) {
	b[0] = h.Type
	b[1] = h.Flags
	binary.BigEndian.PutUint16(b[2:4], h.Seq)
	binary.BigEndian.PutUint16(b[4:6], h.PayloadLen)
	b[6] = h.Magic
	b[7] = h.Reserved
}

// ParseHeader descodifica e valida (magic e tamanho máximo) um cabeçalho.
func ParseHeader(b []byte) (Header, error) {
	if len(b) < HeaderLen {
		return Header{}, errors.New("protocol: cabeçalho incompleto")
	}
	h := Header{
		Type:       b[0],
		Flags:      b[1],
		Seq:        binary.BigEndian.Uint16(b[2:4]),
		PayloadLen: binary.BigEndian.Uint16(b[4:6]),
		Magic:      b[6],
		Reserved:   b[7],
	}
	if h.Magic != MagicByte {
		return h, fmt.Errorf("protocol: magic inválido 0x%02x", h.Magic)
	}
	if h.PayloadLen > MaxPayload {
		return h, fmt.Errorf("protocol: payload demasiado grande (%d)", h.PayloadLen)
	}
	return h, nil
}

// NewHeader cria um cabeçalho com o magic preenchido.
func NewHeader(typ, flags uint8, seq uint16, payloadLen int) Header {
	return Header{Type: typ, Flags: flags, Seq: seq, PayloadLen: uint16(payloadLen), Magic: MagicByte}
}

// SeqDiff devolve a distância a-b com tratamento de wraparound
// (>0: a é mais recente que b; <0: mais antigo).
func SeqDiff(a, b uint16) int16 { return int16(a - b) }

// ReadFrame lê uma mensagem TCP (length-prefixed): 8 bytes de cabeçalho e,
// de seguida, exatamente PayloadLen bytes. firstByteTimeout limita a espera
// pelo início da mensagem (0 = espera ociosa sem limite, para sessões
// longas); assim que a mensagem começa, cada leitura tem 5s, para que um
// cliente parado a meio não prenda a goroutine.
func ReadFrame(conn net.Conn, firstByteTimeout time.Duration) (Header, []byte, error) {
	hdr := make([]byte, HeaderLen)
	var dl time.Time
	if firstByteTimeout > 0 {
		dl = time.Now().Add(firstByteTimeout)
	}
	if err := conn.SetReadDeadline(dl); err != nil {
		return Header{}, nil, err
	}
	if _, err := io.ReadFull(conn, hdr[:1]); err != nil {
		return Header{}, nil, err
	}
	if err := conn.SetReadDeadline(time.Now().Add(IOTimeout)); err != nil {
		return Header{}, nil, err
	}
	if _, err := io.ReadFull(conn, hdr[1:]); err != nil {
		return Header{}, nil, err
	}
	h, err := ParseHeader(hdr) // valida magic e PayloadLen <= 2048
	if err != nil {
		return h, nil, err
	}
	payload := make([]byte, h.PayloadLen)
	if h.PayloadLen > 0 {
		if err := conn.SetReadDeadline(time.Now().Add(IOTimeout)); err != nil {
			return h, nil, err
		}
		if _, err := io.ReadFull(conn, payload); err != nil {
			return h, nil, err
		}
	}
	return h, payload, nil
}

// WriteFrame envia cabeçalho+payload num único Write.
func WriteFrame(conn net.Conn, h Header, payload []byte) error {
	if len(payload) > MaxPayload {
		return errors.New("protocol: payload demasiado grande")
	}
	h.PayloadLen = uint16(len(payload))
	h.Magic = MagicByte
	buf := make([]byte, HeaderLen+len(payload))
	h.Marshal(buf)
	copy(buf[HeaderLen:], payload)
	if err := conn.SetWriteDeadline(time.Now().Add(IOTimeout)); err != nil {
		return err
	}
	_, err := conn.Write(buf)
	return err
}
