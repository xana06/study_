package protocol

import (
	"fmt"
	"testing"
)

func TestSeqDiffWraparound(t *testing.T) {
	if SeqDiff(2, 65534) <= 0 {
		t.Fatal("2 deve ser mais recente que 65534 após wraparound")
	}
	if SeqDiff(65534, 2) >= 0 {
		t.Fatal("65534 deve ser mais antigo que 2")
	}
	if SeqDiff(7, 7) != 0 {
		t.Fatal("diferença de iguais deve ser 0")
	}
}

func TestHistoryBounded(t *testing.T) {
	h := NewHistory(100)
	for i := 0; i < 1000; i++ {
		if h.Seen(fmt.Sprint("m", i)) {
			t.Fatalf("m%d não devia ter sido visto", i)
		}
	}
	if h.Len() != 100 {
		t.Fatalf("histórico cresceu para %d, esperado 100", h.Len())
	}
	if !h.Seen("m999") {
		t.Fatal("entrada recente devia estar no histórico")
	}
	if h.Seen("m0") {
		t.Fatal("entrada antiga devia ter sido esquecida")
	}
}

func TestRewriteEventKeepsMessageID(t *testing.T) {
	d, err := EncodeEvent(7, 2, Event{Topic: "north/s1/temp", MessageID: "p1-7", Value: 1.5, Timestamp: 42})
	if err != nil {
		t.Fatal(err)
	}
	r := RewriteEvent(d, 900, 1)
	h, ev, err := DecodeDatagram(r)
	if err != nil {
		t.Fatal(err)
	}
	if h.Seq != 900 || h.Flags != 1 || ev.MessageID != "p1-7" || ev.Topic != "north/s1/temp" {
		t.Fatalf("reescrita incorreta: %+v %+v", h, ev)
	}
	if oh, _, _ := DecodeDatagram(d); oh.Seq != 7 || oh.Flags != 2 {
		t.Fatal("o original não pode ser alterado")
	}
}

func TestDecodeRejectsInvalidQoS(t *testing.T) {
	d, _ := EncodeEvent(1, 1, Event{Topic: "a/b/c", MessageID: "x", Timestamp: 1})
	d[1] = 0
	if _, _, err := DecodeDatagram(d); err == nil {
		t.Fatal("qos 0 devia ser rejeitado")
	}
}

func TestBrokerHelloAndResp(t *testing.T) {
	p, err := EncodeHello(Hello{Role: RoleBroker, ID: "broker1", UDPPort: 7311})
	if err != nil {
		t.Fatal(err)
	}
	h, err := DecodeHello(p)
	if err != nil || h.Role != RoleBroker || h.ID != "broker1" || h.UDPPort != 7311 {
		t.Fatalf("Hello de broker incorreto: %+v %v", h, err)
	}
	r, err := EncodeBrokerResp(7321, "broker2")
	if err != nil {
		t.Fatal(err)
	}
	port, id, err := DecodeBrokerResp(r)
	if err != nil || port != 7321 || id != "broker2" {
		t.Fatalf("Resp de broker incorreta: port=%d id=%q err=%v", port, id, err)
	}
}
