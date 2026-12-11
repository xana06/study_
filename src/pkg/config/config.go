// Package config implementa o parser dos ficheiros "chave = valor"
// (secção 5.2, Tabelas 4 e 5). Não há valores por omissão.
package config

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"cc-tp2-pl7-g04/pkg/protocol"
)

// Papéis (subcomandos) aceites.
const (
	RoleBroker     = "broker"
	RolePublisher  = "publisher"
	RoleSubscriber = "subscriber"
)

// PublishSpec: "publish = <topico> qos=<1|2> count=<n> rate=<por segundo>".
type PublishSpec struct {
	Topic string
	QoS   int
	Count int
	Rate  float64
}

// SubscribeSpec: "<filtro> qos=<1|2>".
type SubscribeSpec struct {
	Filter string
	QoS    int
}

// AtAction: "at = <segundos> subscribe=<filtro> qos=<1|2>" ou
// "at = <segundos> unsubscribe=<filtro>". At conta desde o arranque do processo.
type AtAction struct {
	At          time.Duration
	Unsubscribe bool
	Filter      string
	QoS         int // só em subscribe
}

type Config struct {
	Bind          string
	ControlPort   int
	DataPort      int
	BrokerControl string
	LogPath       string
	Duration      time.Duration
	StartAfter    time.Duration
	Drain         time.Duration
	EvictAfter    time.Duration // segundos sem ACK de um subscritor até ser expulso
	Peers         []string      // Fase 4: brokers vizinhos

	Publish   []PublishSpec
	Subscribe []SubscribeSpec
	At        []AtAction
}

// Chaves obrigatórias por papel. Faltar uma é um erro fatal.
var required = map[string][]string{
	RoleBroker:     {"bind", "control_port", "data_port", "duration", "evict_after"},
	RolePublisher:  {"broker_control", "log", "start_after", "drain"},
	RoleSubscriber: {"broker_control", "log", "duration"},
}

// Chaves que podem repetir-se (zero ou mais vezes).
var repeatable = map[string]bool{"peer": true, "publish": true, "subscribe": true, "at": true}

// Load lê e valida o ficheiro de configuração para o papel indicado.
func Load(path, role string) (*Config, error) {
	reqKeys, ok := required[role]
	if !ok {
		return nil, fmt.Errorf("config: papel desconhecido %q", role)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	defer f.Close()

	c := &Config{}
	seen := map[string]bool{}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		// '#' inicia um comentário até ao fim da linha.
		line, _, _ := strings.Cut(sc.Text(), "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, val, found := strings.Cut(line, "=")
		if !found {
			return nil, fmt.Errorf("config:%d: linha sem '=': %q", n, line)
		}
		key, val = strings.TrimSpace(key), strings.TrimSpace(val)
		if seen[key] && !repeatable[key] {
			return nil, fmt.Errorf("config:%d: chave duplicada %q", n, key)
		}
		if err := c.set(key, val); err != nil {
			return nil, fmt.Errorf("config:%d: %w", n, err)
		}
		seen[key] = true
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	for _, k := range reqKeys {
		if !seen[k] {
			return nil, fmt.Errorf("config: chave obrigatória em falta: %q", k)
		}
	}
	return c, nil
}

// set interpreta uma chave das Tabelas 4/5. Chaves de outros papéis são
// aceites e validadas (um teste pode dá-las sem as usar); chaves fora das
// tabelas são erro.
func (c *Config) set(key, val string) error {
	var err error
	switch key {
	case "bind":
		c.Bind, err = nonEmpty(key, val)
	case "control_port":
		c.ControlPort, err = port(key, val)
	case "data_port":
		c.DataPort, err = port(key, val)
	case "broker_control":
		c.BrokerControl, err = hostPort(key, val)
	case "log":
		c.LogPath, err = nonEmpty(key, val)
	case "duration":
		c.Duration, err = dur(key, val)
	case "start_after":
		c.StartAfter, err = dur(key, val)
	case "drain":
		c.Drain, err = dur(key, val)
	case "evict_after":
		if c.EvictAfter, err = dur(key, val); err == nil && c.EvictAfter <= 0 {
			err = fmt.Errorf("evict_after: tem de ser > 0")
		}
	case "peer":
		var p string
		if p, err = hostPort(key, val); err == nil {
			c.Peers = append(c.Peers, p)
		}
	case "publish":
		var p PublishSpec
		if p, err = parsePublish(val); err == nil {
			c.Publish = append(c.Publish, p)
		}
	case "subscribe":
		var s SubscribeSpec
		if s, err = parseSubscribe(val); err == nil {
			c.Subscribe = append(c.Subscribe, s)
		}
	case "at":
		var a AtAction
		if a, err = parseAt(val); err == nil {
			c.At = append(c.At, a)
		}
	default:
		err = fmt.Errorf("chave desconhecida %q", key)
	}
	return err
}

// options separa "termo nome=valor nome=valor" (strings.Fields) num mapa;
// as opções têm de estar todas presentes, sem extras nem repetições.
func options(val string, want ...string) (first string, opts map[string]string, err error) {
	fields := strings.Fields(val)
	if len(fields) == 0 {
		return "", nil, fmt.Errorf("valor vazio")
	}
	opts = map[string]string{}
	for _, f := range fields[1:] {
		k, v, ok := strings.Cut(f, "=")
		if !ok || v == "" {
			return "", nil, fmt.Errorf("opção inválida %q", f)
		}
		if _, dup := opts[k]; dup {
			return "", nil, fmt.Errorf("opção repetida %q", k)
		}
		opts[k] = v
	}
	if len(opts) != len(want) {
		return "", nil, fmt.Errorf("esperadas as opções %v", want)
	}
	for _, w := range want {
		if _, ok := opts[w]; !ok {
			return "", nil, fmt.Errorf("opção em falta: %q", w)
		}
	}
	return fields[0], opts, nil
}

func parsePublish(val string) (PublishSpec, error) {
	topic, o, err := options(val, "qos", "count", "rate")
	if err != nil {
		return PublishSpec{}, fmt.Errorf("publish: %w", err)
	}
	if !protocol.ValidTopic(topic) {
		return PublishSpec{}, fmt.Errorf("publish: tópico inválido %q (regiao/estacao/metrica)", topic)
	}
	qos, err := qosVal(o["qos"])
	if err != nil {
		return PublishSpec{}, fmt.Errorf("publish: %w", err)
	}
	count, err1 := strconv.Atoi(o["count"])
	rate, err2 := strconv.ParseFloat(o["rate"], 64)
	if err1 != nil || err2 != nil || count < 1 || rate <= 0 {
		return PublishSpec{}, fmt.Errorf("publish: count (>0) e rate (>0) inválidos")
	}
	return PublishSpec{Topic: topic, QoS: qos, Count: count, Rate: rate}, nil
}

func parseSubscribe(val string) (SubscribeSpec, error) {
	filter, o, err := options(val, "qos")
	if err != nil {
		return SubscribeSpec{}, fmt.Errorf("subscribe: %w", err)
	}
	if !protocol.ValidFilter(filter) {
		return SubscribeSpec{}, fmt.Errorf("subscribe: filtro inválido %q", filter)
	}
	qos, err := qosVal(o["qos"])
	if err != nil {
		return SubscribeSpec{}, fmt.Errorf("subscribe: %w", err)
	}
	return SubscribeSpec{Filter: filter, QoS: qos}, nil
}

// parseAt: "<segundos> subscribe=<filtro> qos=<1|2>" | "<segundos> unsubscribe=<filtro>".
func parseAt(val string) (AtAction, error) {
	fields := strings.Fields(val)
	if len(fields) < 2 {
		return AtAction{}, fmt.Errorf("at: formato inválido")
	}
	at, err := dur("at", fields[0])
	if err != nil {
		return AtAction{}, err
	}
	k, filter, ok := strings.Cut(fields[1], "=")
	if !ok || !protocol.ValidFilter(filter) {
		return AtAction{}, fmt.Errorf("at: filtro inválido %q", fields[1])
	}
	switch k {
	case "unsubscribe":
		if len(fields) != 2 {
			return AtAction{}, fmt.Errorf("at: unsubscribe não leva opções")
		}
		return AtAction{At: at, Unsubscribe: true, Filter: filter}, nil
	case "subscribe":
		if len(fields) != 3 {
			return AtAction{}, fmt.Errorf("at: subscribe requer qos=<1|2>")
		}
		q, v, ok := strings.Cut(fields[2], "=")
		if !ok || q != "qos" {
			return AtAction{}, fmt.Errorf("at: opção inválida %q", fields[2])
		}
		qos, err := qosVal(v)
		if err != nil {
			return AtAction{}, fmt.Errorf("at: %w", err)
		}
		return AtAction{At: at, Filter: filter, QoS: qos}, nil
	}
	return AtAction{}, fmt.Errorf("at: ação desconhecida %q", k)
}

func qosVal(v string) (int, error) {
	if v != "1" && v != "2" {
		return 0, fmt.Errorf("qos tem de ser 1 ou 2, não %q", v)
	}
	return int(v[0] - '0'), nil
}

func nonEmpty(key, v string) (string, error) {
	if v == "" {
		return "", fmt.Errorf("%s: valor vazio", key)
	}
	return v, nil
}

func hostPort(key, v string) (string, error) {
	i := strings.LastIndex(v, ":")
	if i <= 0 {
		return "", fmt.Errorf("%s: esperado endereço:porta, não %q", key, v)
	}
	if _, err := port(key, v[i+1:]); err != nil {
		return "", err
	}
	return v, nil
}

func port(key, v string) (int, error) {
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		return 0, fmt.Errorf("%s: porta inválida %q", key, v)
	}
	return n, nil
}

// dur: segundos (inteiro), ou duração Go ("1500ms") por conveniência.
func dur(key, v string) (time.Duration, error) {
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second, nil
	}
	if d, err := time.ParseDuration(v); err == nil && d >= 0 {
		return d, nil
	}
	return 0, fmt.Errorf("%s: duração inválida %q", key, v)
}
