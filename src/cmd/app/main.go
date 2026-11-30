// Comando único: app {broker|publisher|subscriber} --id <id> --config <ficheiro>
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"cc-tp2-pl7-g04/pkg/broker"
	"cc-tp2-pl7-g04/pkg/config"
	"cc-tp2-pl7-g04/pkg/publisher"
	"cc-tp2-pl7-g04/pkg/subscriber"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	role := os.Args[1]
	var run func(context.Context, string, *config.Config) error
	switch role {
	case config.RoleBroker:
		run = broker.Run
	case config.RolePublisher:
		run = publisher.Run
	case config.RoleSubscriber:
		run = subscriber.Run
	default:
		usage()
	}

	fs := flag.NewFlagSet(role, flag.ExitOnError)
	id := fs.String("id", "", "identificador do processo")
	path := fs.String("config", "", "caminho (absoluto) do ficheiro de configuração")
	_ = fs.Parse(os.Args[2:])
	if *id == "" || *path == "" {
		fmt.Fprintln(os.Stderr, "erro: --id e --config são obrigatórios")
		os.Exit(2)
	}
	cfg, err := config.Load(*path, role)
	if err != nil {
		fmt.Fprintln(os.Stderr, "erro:", err)
		os.Exit(1)
	}

	// SIGTERM/SIGINT => fecho gracioso (Run fecha sockets e log ao retornar).
	// SIGSTOP e SIGKILL não são apanháveis (garantia do kernel): o log tem
	// flush por linha. Após SIGSTOP+SIGCONT o kernel retoma o processo com
	// todos os sockets TCP/UDP intactos, pelo que nada há a "recuperar":
	// as esperas ociosas não têm deadline e os timers usam o relógio real.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGINT, syscall.SIGCONT)
	go func() {
		for s := range sigs {
			if s != syscall.SIGCONT { // SIGCONT: só retoma, sem ação
				cancel()
			}
		}
	}()

	if err := run(ctx, *id, cfg); err != nil {
		fmt.Fprintln(os.Stderr, "erro:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "uso: app {broker|publisher|subscriber} --id <id> --config <ficheiro>")
	os.Exit(2)
}
