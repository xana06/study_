package protocol

import (
	"encoding/binary"
	"errors"
)

// SubControl (TCP). Tipos de mensagem (campo Type do cabeçalho):
//
//		TypeHello       0x01  abre a sessão
//		TypeResp        0x02  resposta a qualquer pedido (Flags: FlagOK/FlagErr)
//		TypeSubscribe   0x04
//		TypeUnsubscribe 0x05
//	 	TypeBye			0x07  fecha a sessão
//
// Payloads (Big-Endian):
//
//	Hello:            [0]role [1]len(id) id... [2B]porta UDP do cliente/broker
//	Resp(Hello cli):  [2B] DATA_PORT do broker (porta UDP do plano de dados)
//	Resp(Hello peer): [2B] DATA_PORT do broker | [1B]len(id) id...
//	Subscribe:        [0]qos [1]len(filtro) filtro...
//	Unsubscribe:      [0]len(filtro) filtro...

const (
	TypeHello       uint8 = 0x01
	TypeSubscribe   uint8 = 0x04
	TypeUnsubscribe uint8 = 0x05
	TypeBye         uint8 = 0x07
)

// Papéis no Hello.
const (
	RolePublisher  uint8 = 1
	RoleSubscriber uint8 = 2
	RoleBroker     uint8 = 3
)

type Hello struct {
	Role    uint8
	ID      string
	UDPPort uint16
}

func validRole(r uint8) bool {
	return r == RolePublisher || r == RoleSubscriber || r == RoleBroker
}

func EncodeHello(h Hello) ([]byte, error) {
	if !validRole(h.Role) {
		return nil, errors.New("protocol: papel inválido")
	}
	if h.ID == "" || len(h.ID) > 255 {
		return nil, errors.New("protocol: id inválido")
	}
	b := []byte{h.Role, byte(len(h.ID))}
	b = append(b, h.ID...)
	return binary.BigEndian.AppendUint16(b, h.UDPPort), nil
}

func DecodeHello(p []byte) (Hello, error) {
	if len(p) < 2 || p[1] == 0 || len(p) != 2+int(p[1])+2 {
		return Hello{}, errors.New("protocol: hello malformado")
	}
	l := int(p[1])
	h := Hello{Role: p[0], ID: string(p[2 : 2+l]), UDPPort: binary.BigEndian.Uint16(p[2+l:])}
	if !validRole(h.Role) {
		return Hello{}, errors.New("protocol: papel inválido")
	}
	return h, nil
}

func EncodeDataPort(port uint16) []byte { return binary.BigEndian.AppendUint16(nil, port) }

func DecodeDataPort(p []byte) (uint16, error) {
	if len(p) != 2 {
		return 0, errors.New("protocol: resposta malformada")
	}
	return binary.BigEndian.Uint16(p), nil
}

// EncodeBrokerResp codifica a resposta ao Hello de um broker vizinho:
// DATA_PORT (2B) + len(id) (1B) + id.
func EncodeBrokerResp(port uint16, id string) ([]byte, error) {
	if id == "" || len(id) > 255 {
		return nil, errors.New("protocol: id inválido")
	}
	b := binary.BigEndian.AppendUint16(nil, port)
	b = append(b, byte(len(id)))
	return append(b, id...), nil
}

func DecodeBrokerResp(p []byte) (uint16, string, error) {
	if len(p) < 3 || p[2] == 0 || len(p) != 3+int(p[2]) {
		return 0, "", errors.New("protocol: resposta de broker malformada")
	}
	return binary.BigEndian.Uint16(p[:2]), string(p[3:]), nil
}

func EncodeSubscribe(filter string, qos uint8) ([]byte, error) {
	if !ValidFilter(filter) || (qos != 1 && qos != 2) {
		return nil, errors.New("protocol: subscrição inválida")
	}
	return append([]byte{qos, byte(len(filter))}, filter...), nil
}

func DecodeSubscribe(p []byte) (string, uint8, error) {
	if len(p) < 2 || len(p) != 2+int(p[1]) {
		return "", 0, errors.New("protocol: subscribe malformado")
	}
	f := string(p[2:])
	if !ValidFilter(f) || (p[0] != 1 && p[0] != 2) {
		return "", 0, errors.New("protocol: subscrição inválida")
	}
	return f, p[0], nil
}

func EncodeUnsubscribe(filter string) ([]byte, error) {
	if !ValidFilter(filter) {
		return nil, errors.New("protocol: filtro inválido")
	}
	return append([]byte{byte(len(filter))}, filter...), nil
}

func DecodeUnsubscribe(p []byte) (string, error) {
	if len(p) < 1 || len(p) != 1+int(p[0]) {
		return "", errors.New("protocol: unsubscribe malformado")
	}
	f := string(p[1:])
	if !ValidFilter(f) {
		return "", errors.New("protocol: filtro inválido")
	}
	return f, nil
}
