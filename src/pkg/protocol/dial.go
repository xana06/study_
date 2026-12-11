package protocol

import (
	"context"
	"net"
	"time"
)

// Parâmetros do retry da ligação TCP inicial (SubControl).
const (
	DialRetryInterval = 50 * time.Millisecond
	DialRetryMax      = 10 * time.Second
)

// DialRetry liga por TCP a addr, repetindo a tentativa a cada interval
// (p.ex. enquanto o broker ainda não está à escuta) até maxWait ou até ctx
// ser cancelado. Devolve o último erro de ligação se esgotar o tempo.
func DialRetry(ctx context.Context, addr string, interval, maxWait time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, maxWait)
	defer cancel()
	d := net.Dialer{Timeout: IOTimeout}
	for {
		conn, err := d.DialContext(ctx, "tcp", addr)
		if err == nil {
			return conn, nil
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(interval):
		}
	}
}
