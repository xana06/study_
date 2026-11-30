#!/usr/bin/env bash
# Compila (se necessário) e executa bin/app, repassando todos os argumentos.
# Seguro para invocações simultâneas: a compilação é serializada com flock e
# o binário é publicado com um mv atómico (nunca se executa um binário parcial).
set -Eeuo pipefail

# Ambientes não-interativos podem ter um PATH reduzido: garante o compilador Go.
export PATH="$PATH:/usr/local/go/bin"

here=$(cd "$(dirname "$0")" && pwd)
bin="$here/bin/app"
mkdir -p "$here/bin"
# Imagem sem rede nem HOME garantido: cache e VCS não podem depender disso.
export GOCACHE="${GOCACHE:-$here/bin/.gocache}" GOFLAGS="-buildvcs=false" GO111MODULE=on GOPROXY=off

needs_build() {
  [[ ! -x "$bin" ]] && return 0
  # Recompila se algum ficheiro-fonte for mais recente que o binário.
  [[ -n "$(find "$here/src" -type f -newer "$bin" -print -quit)" ]]
}

build() {
  # Dentro do lock: re-verifica (outro processo pode ter compilado entretanto).
  needs_build || return 0
  local tmp="$here/bin/app.tmp.$$"
  if ! command -v go >/dev/null 2>&1; then
    echo "run.sh: compilador 'go' não encontrado no PATH ($PATH)" >&2
    exit 1
  fi
  (cd "$here/src" && go build -o "$tmp" ./cmd/app) >&2 || { rm -f "$tmp"; exit 1; }
  mv -f "$tmp" "$bin"   # rename(2) é atómico no mesmo filesystem
}

LOCK_DIR="$here/bin/.build.lockdir"

if needs_build; then
  # Tenta adquirir o lock de forma atómica. Se falhar, fica em espera curta.
  while ! mkdir "$LOCK_DIR" 2>/dev/null; do
    sleep 0.1
  done

  # Garante que o lock é sempre libertado, mesmo se o script for interrompido
  trap 'rmdir "$LOCK_DIR" 2>/dev/null' EXIT

  # Executa a compilação (a função build tem dupla verificação interna)
  build

  # Liberta o lock e limpa o trap
  rmdir "$LOCK_DIR" 2>/dev/null
  trap - EXIT
fi

# Arranca a aplicação substituindo o processo do shell
exec "$bin" "$@"
