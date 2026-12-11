#!/usr/bin/env bash
# Compila (se necessário) e executa bin/app, repassando todos os argumentos.
# Seguro para invocações simultâneas: lock flock(1) libertado pelo kernel,
# verificação de integridade por hash SHA-256 de src/ e mv atómico.
set -Eeuo pipefail

export PATH="$PATH:/usr/local/go/bin"

here=$(cd "$(dirname "$0")" && pwd)
bin="$here/bin/app"
sumfile="$here/bin/app.sum"
mkdir -p "$here/bin"
export GOCACHE="${GOCACHE:-$here/bin/.gocache}" GOFLAGS="-buildvcs=false" GO111MODULE=on GOPROXY=off

src_hash() {
  (cd "$here/src" && find . -type f | sort | xargs sha256sum | sha256sum | awk '{print $1}')
}

needs_build() {
  [[ ! -x "$bin" || ! -f "$sumfile" ]] && return 0
  [[ "$(cat "$sumfile" 2>/dev/null || true)" != "$(src_hash)" ]]
}

build() {
  needs_build || return 0
  local tmp="$here/bin/app.tmp.$$"
  local hash
  hash=$(src_hash)
  if ! command -v go >/dev/null 2>&1; then
    echo "run.sh: compilador 'go' não encontrado no PATH ($PATH)" >&2
    exit 1
  fi
  (cd "$here/src" && go build -o "$tmp" ./cmd/app) >&2 || { rm -f "$tmp"; exit 1; }
  mv -f "$tmp" "$bin"
  printf '%s\n' "$hash" > "$sumfile"
}

# Lock com flock(1): o kernel liberta-o automaticamente quando o descritor fecha,
# mesmo após SIGKILL (sem locks órfãos nem PIDs reutilizados). Sem flock, compila
# na mesma: build() escreve num ficheiro temporário próprio e faz mv atómico.
if needs_build; then
  if command -v flock >/dev/null 2>&1; then
    exec 9>"$here/bin/.build.lock"
    flock 9
    build      # volta a verificar o hash: outro processo pode já ter compilado
    exec 9>&-
  else
    build
  fi
fi

exec "$bin" "$@"
