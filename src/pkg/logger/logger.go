// Package logger escreve o registo de publicações/entregas (secção 5.2):
// uma linha "<timestamp_ms> <id> <topico> <message_id>" por evento.
package logger

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// Logger é seguro para uso concorrente.
type Logger struct {
	mu sync.Mutex
	f  *os.File
	id string // valor de --id
}

// New cria (ou trunca, se já existir) o ficheiro de log para esta execução.
func New(path, id string) (*Logger, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return nil, fmt.Errorf("logger: %w", err)
	}
	return &Logger{f: f, id: id}, nil
}

// Record regista uma publicação (publicador) ou entrega (subscritor).
func (l *Logger) Record(topic, messageID string) error {
	// Relógio do sistema, em ms desde a época Unix (não monotónico).
	ts := time.Now().UnixMilli()

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return fmt.Errorf("logger: fechado")
	}
	// Escrita direta em *os.File (syscall write(2), sem buffer de utilizador):
	// fica imediatamente no page cache do kernel e sobrevive a SIGKILL,
	// sem penalizar a cadência com fsync(2) por linha.
	_, err := fmt.Fprintf(l.f, "%d %s %s %s\n", ts, l.id, topic, messageID)
	return err
}

// Close é idempotente.
func (l *Logger) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}
