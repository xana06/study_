package subscriber_test

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"cc-tp2-pl7-g04/pkg/broker"
	"cc-tp2-pl7-g04/pkg/config"
	"cc-tp2-pl7-g04/pkg/protocol"
	"cc-tp2-pl7-g04/pkg/subscriber"
)

func TestAtDynamicSubscribeAndUnsubscribe(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	tcpPort := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	u, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	udpPort := u.LocalAddr().(*net.UDPAddr).Port
	u.Close()

	bCfg := &config.Config{
		Bind: "127.0.0.1", ControlPort: tcpPort, DataPort: udpPort,
		Duration: 15 * time.Second, EvictAfter: 10 * time.Second,
	}
	bCtx, bCancel := context.WithCancel(context.Background())
	bDone := make(chan struct{})
	go func() { defer close(bDone); _ = broker.Run(bCtx, "b1", bCfg) }()
	t.Cleanup(func() { bCancel(); <-bDone })

	ctrlAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(tcpPort))
	dataAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: udpPort}

	logPath := filepath.Join(t.TempDir(), "sub_at.log")
	sCfg := &config.Config{
		BrokerControl: ctrlAddr,
		LogPath:       logPath,
		Duration:      2600 * time.Millisecond,
		Subscribe:     []config.SubscribeSpec{{Filter: "north/station7/humidity", QoS: 2}},
		At: []config.AtAction{
			{At: 900 * time.Millisecond, Unsubscribe: true, Filter: "north/station7/humidity"},
			{At: 1500 * time.Millisecond, Unsubscribe: false, Filter: "north/station7/temperature", QoS: 1},
		},
	}

	sDone := make(chan error, 1)
	go func() { sDone <- subscriber.Run(context.Background(), "s_at", sCfg) }()

	pub, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pub.Close()

	send := func(seq uint16, topic, msgID string) {
		pkt, err := protocol.EncodeEvent(seq, 2, protocol.Event{
			Topic: topic, MessageID: msgID, Value: 20.0, Timestamp: time.Now().UnixMilli(),
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pub.WriteToUDP(pkt, dataAddr); err != nil {
			t.Fatal(err)
		}
	}

	// Fase 1 (t ~ 350ms): humidity ativo, temperature inativo.
	time.Sleep(350 * time.Millisecond)
	send(1, "north/station7/humidity", "hum-before")
	send(2, "north/station7/temperature", "temp-before")

	// Fase 2 (t ~ 1200ms): ambos inativos (após unsubscribe de humidity aos 900ms).
	time.Sleep(850 * time.Millisecond)
	send(3, "north/station7/humidity", "hum-after-unsub")
	send(4, "north/station7/temperature", "temp-mid")

	// Fase 3 (t ~ 1900ms): temperature ativo (após subscribe aos 1500ms), humidity inativo.
	time.Sleep(700 * time.Millisecond)
	send(5, "north/station7/humidity", "hum-late")
	send(6, "north/station7/temperature", "temp-after-sub")

	if err := <-sDone; err != nil {
		t.Fatalf("subscriber.Run falhou: %v", err)
	}

	raw, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if fields := strings.Fields(line); len(fields) == 4 {
			got[fields[3]] = true
		}
	}

	if !got["hum-before"] {
		t.Fatal("devia ter recebido hum-before antes do unsubscribe")
	}
	if got["hum-after-unsub"] || got["hum-late"] {
		t.Fatalf("recebeu humidity após unsubscribe: %v", got)
	}
	if got["temp-before"] || got["temp-mid"] {
		t.Fatalf("recebeu temperature antes do at subscribe: %v", got)
	}
	if !got["temp-after-sub"] {
		t.Fatal("devia ter recebido temp-after-sub após o at subscribe")
	}
}
