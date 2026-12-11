package publisher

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
	"cc-tp2-pl7-g04/pkg/subscriber"
)

func freePort(t *testing.T) (tcp, udp int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	u, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	return l.Addr().(*net.TCPAddr).Port, u.LocalAddr().(*net.UDPAddr).Port
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	b, _ := os.ReadFile(path)
	if s := strings.TrimSpace(string(b)); s != "" {
		return strings.Split(s, "\n")
	}
	return nil
}

// Reiniciar um publicador com o mesmo --id (broker e subscritor reais, G2):
// a 2.ª execução tem de produzir message_id novos, senão o broker e o
// subscritor descartá-la-iam como duplicada (histórico de 10 000 entradas).
func TestPublisherRestartSameIDIsNotDeduplicated(t *testing.T) {
	tp, up := freePort(t)
	ctrl := net.JoinHostPort("127.0.0.1", strconv.Itoa(tp))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	brokerDone := make(chan struct{})
	go func() {
		defer close(brokerDone)
		_ = broker.Run(ctx, "b", &config.Config{Bind: "127.0.0.1", ControlPort: tp, DataPort: up, Duration: 30 * time.Second, EvictAfter: 30 * time.Second})
	}()
	defer func() { cancel(); <-brokerDone }()

	dir := t.TempDir()
	subLog := filepath.Join(dir, "sub.log")
	subCtx, subCancel := context.WithCancel(ctx)
	subDone := make(chan struct{})
	go func() {
		defer close(subDone)
		_ = subscriber.Run(subCtx, "s1", &config.Config{
			BrokerControl: ctrl, LogPath: subLog, Duration: 30 * time.Second,
			Subscribe: []config.SubscribeSpec{{Filter: "north/*", QoS: 2}},
		})
	}()
	time.Sleep(300 * time.Millisecond) // sessão + subscrição registadas

	var ids []string
	for run := 0; run < 2; run++ {
		pubLog := filepath.Join(dir, "pub"+strconv.Itoa(run)+".log")
		cfg := &config.Config{
			BrokerControl: ctrl, LogPath: pubLog, Drain: 5 * time.Second,
			Publish: []config.PublishSpec{{Topic: "north/station7/temperature", QoS: 2, Count: 3, Rate: 50}},
		}
		if err := Run(ctx, "p1", cfg); err != nil {
			t.Fatal(err)
		}
		for _, l := range readLines(t, pubLog) {
			ids = append(ids, strings.Fields(l)[3])
		}
	}
	time.Sleep(300 * time.Millisecond)
	subCancel()
	<-subDone

	uniq := map[string]bool{}
	for _, id := range ids {
		if strings.ContainsAny(id, " \t") || !strings.HasPrefix(id, "p1-") {
			t.Fatalf("message_id mal formado: %q", id)
		}
		uniq[id] = true
	}
	if len(ids) != 6 || len(uniq) != 6 {
		t.Fatalf("2 execuções x 3 publicações devem dar 6 message_id distintos, obteve %v", ids)
	}
	if got := readLines(t, subLog); len(got) != 6 {
		t.Fatalf("subscritor devia registar as 6 publicações (sem colisão após reinício), registou %d: %v", len(got), got)
	}
}
