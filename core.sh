#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RUN_SH="${RUN_SH:-$SCRIPT_DIR/run.sh}"
WORK_DIR="${WORK_DIR:-/tmp/core_tp2}"
mkdir -p "$WORK_DIR"

usage() {
  cat <<'EOF'
Uso:
  ./test_tp2.sh gen-configs                  Gera configs para todos os cenários em /tmp/core_tp2
  ./test_tp2.sh print-cmds <cenario>         Imprime os comandos ./run.sh por nó do CORE
  ./test_tp2.sh loss-on <no> <iface> <pct>   Aplica perda (ex.: 15%) numa interface do nó CORE
  ./test_tp2.sh loss-off <no> <iface>        Remove perda de rede numa interface do nó CORE
  ./test_tp2.sh pause-test <pid_sub> <seg>   Envia SIGSTOP por <seg>s e depois SIGCONT
  ./test_tp2.sh check-logs <prefixo>         Resume contagens e duplicados nos ficheiros .log

Cenários disponíveis em print-cmds:
  loss-g1           1 broker, perda na rede, qos=1 (permite duplicados/retransmissões)
  loss-g2           1 broker, perda na rede, qos=2 (sem duplicados no registo do subscritor)
  evict             1 broker, sub1 parado > evict_after (expulso), sub2 parado < evict_after (recupera)
  fase3-filtros     1 broker, filtros sobrepostos (cópia única) + unsubscribe dinâmico via 'at'
  multibroker       3 brokers (broker1-broker2-broker3) + subscrição tardia via 'at'
  multibroker-flood 3 brokers em modo TP2_FLOODING=1 (para comparar métricas no relatório)
EOF
}

gen_configs() {
  # --- Cenário 1: Perda de pacotes em G1 (at-least-once) ---
  cat <<EOF > "$WORK_DIR/loss_g1_broker1.conf"
bind = 10.0.3.20
control_port = 5101
data_port = 6101
duration = 25
evict_after = 5
EOF

  cat <<EOF > "$WORK_DIR/loss_g1_sub1.conf"
broker_control = 10.0.3.20:5101
bind = 10.0.2.31
log = $WORK_DIR/loss_g1_sub1.log
duration = 22
subscribe = north/station7/temperature qos=1
EOF

  cat <<EOF > "$WORK_DIR/loss_g1_pub1.conf"
broker_control = 10.0.3.20:5101
bind = 10.0.1.10
log = $WORK_DIR/loss_g1_pub1.log
start_after = 2
drain = 6
publish = north/station7/temperature qos=1 count=40 rate=10
EOF

  # --- Cenário 2: Perda de pacotes em G2 (exactly-once no registo) ---
  cat <<EOF > "$WORK_DIR/loss_g2_broker1.conf"
bind = 10.0.3.20
control_port = 5201
data_port = 6201
duration = 25
evict_after = 5
EOF

  cat <<EOF > "$WORK_DIR/loss_g2_sub1.conf"
broker_control = 10.0.3.20:5201
bind = 10.0.2.31
log = $WORK_DIR/loss_g2_sub1.log
duration = 22
subscribe = north/station7/temperature qos=2
EOF

  cat <<EOF > "$WORK_DIR/loss_g2_pub1.conf"
broker_control = 10.0.3.20:5201
bind = 10.0.1.10
log = $WORK_DIR/loss_g2_pub1.log
start_after = 2
drain = 6
publish = north/station7/temperature qos=2 count=40 rate=10
EOF

  # --- Cenário 3: SIGSTOP > evict_after (expulsão) vs SIGSTOP < evict_after (recuperação) ---
  cat <<EOF > "$WORK_DIR/evict_broker1.conf"
bind = 10.0.3.20
control_port = 5301
data_port = 6301
duration = 32
evict_after = 5
EOF

  cat <<EOF > "$WORK_DIR/evict_sub1.conf"
broker_control = 10.0.3.20:5301
bind = 10.0.2.31
log = $WORK_DIR/evict_sub1.log
duration = 28
subscribe = north/station7/temperature qos=2
EOF

  cat <<EOF > "$WORK_DIR/evict_sub2.conf"
broker_control = 10.0.3.20:5301
bind = 10.0.2.32
log = $WORK_DIR/evict_sub2.log
duration = 28
subscribe = north/station7/temperature qos=2
EOF

  cat <<EOF > "$WORK_DIR/evict_pub1.conf"
broker_control = 10.0.3.20:5301
bind = 10.0.1.10
log = $WORK_DIR/evict_pub1.log
start_after = 2
drain = 6
publish = north/station7/temperature qos=2 count=22 rate=1
EOF

  # --- Cenário 4: Fase 3 (Filtros sobrepostos + unsubscribe dinâmico) ---
  cat <<EOF > "$WORK_DIR/f3_broker1.conf"
bind = 10.0.3.20
control_port = 5351
data_port = 6351
duration = 25
evict_after = 5
EOF

  # sub1 tem filtros sobrepostos (recebe 1 cópia por publicação) e cancela aos 8s
  cat <<EOF > "$WORK_DIR/f3_sub1.conf"
broker_control = 10.0.3.20:5351
bind = 10.0.2.31
log = $WORK_DIR/f3_sub1.log
duration = 20
subscribe = north/* qos=1
subscribe = north/station7/temperature qos=2
at = 8 unsubscribe=north/*
at = 8 unsubscribe=north/station7/temperature
EOF

  cat <<EOF > "$WORK_DIR/f3_pub1.conf"
broker_control = 10.0.3.20:5351
bind = 10.0.1.10
log = $WORK_DIR/f3_pub1.log
start_after = 2
drain = 4
publish = north/station7/temperature qos=2 count=15 rate=1
EOF

  # --- Cenário 5: Multi-broker (broker1 -> broker2 -> broker3) + 'at' ---
  cat <<EOF > "$WORK_DIR/mb_broker1.conf"
bind = 10.0.3.20
control_port = 5401
data_port = 6401
duration = 30
evict_after = 5
peer = 10.0.4.20:5402
EOF

  cat <<EOF > "$WORK_DIR/mb_broker2.conf"
bind = 10.0.4.20
control_port = 5402
data_port = 6402
duration = 30
evict_after = 5
peer = 10.0.3.20:5401
peer = 10.0.5.20:5403
EOF

  cat <<EOF > "$WORK_DIR/mb_broker3.conf"
bind = 10.0.5.20
control_port = 5403
data_port = 6403
duration = 30
evict_after = 5
peer = 10.0.4.20:5402
EOF

  cat <<EOF > "$WORK_DIR/mb_sub1.conf"
broker_control = 10.0.5.20:5403
bind = 10.0.2.31
log = $WORK_DIR/mb_sub1.log
duration = 25
at = 7 subscribe=north/* qos=2
EOF

  cat <<EOF > "$WORK_DIR/mb_pub1.conf"
broker_control = 10.0.3.20:5401
bind = 10.0.1.10
log = $WORK_DIR/mb_pub1.log
start_after = 2
drain = 5
publish = north/station7/temperature qos=2 count=20 rate=1
publish = south/station1/humidity qos=2 count=20 rate=1
EOF

  echo "Configurações criadas em $WORK_DIR"
}

print_cmds() {
  local scenario="${1:-}"
  case "$scenario" in
    loss-g1)
      echo "[broker1] cd /tmp && $RUN_SH broker --id broker1 --config $WORK_DIR/loss_g1_broker1.conf"
      echo "[sub1]    cd /tmp && $RUN_SH subscriber --id sub1 --config $WORK_DIR/loss_g1_sub1.conf"
      echo "[pub1]    cd /tmp && $RUN_SH publisher --id pub1 --config $WORK_DIR/loss_g1_pub1.conf"
      ;;
    loss-g2)
      echo "[broker1] cd /tmp && $RUN_SH broker --id broker1 --config $WORK_DIR/loss_g2_broker1.conf"
      echo "[sub1]    cd /tmp && $RUN_SH subscriber --id sub1 --config $WORK_DIR/loss_g2_sub1.conf"
      echo "[pub1]    cd /tmp && $RUN_SH publisher --id pub1 --config $WORK_DIR/loss_g2_pub1.conf"
      ;;
    evict)
      echo "[broker1] cd /tmp && $RUN_SH broker --id broker1 --config $WORK_DIR/evict_broker1.conf"
      echo "[sub1]    cd /tmp && $RUN_SH subscriber --id sub1 --config $WORK_DIR/evict_sub1.conf"
      echo "[sub2]    cd /tmp && $RUN_SH subscriber --id sub2 --config $WORK_DIR/evict_sub2.conf"
      echo "[pub1]    cd /tmp && $RUN_SH publisher --id pub1 --config $WORK_DIR/evict_pub1.conf"
      echo "# 1) Pausar sub1 por 7s (> evict_after=5s -> deve ser expulso):"
      echo "#    ./test_tp2.sh pause-test <PID_SUB1> 7"
      echo "# 2) Pausar sub2 por 2s (< evict_after=5s -> deve recuperar 100% após SIGCONT):"
      echo "#    ./test_tp2.sh pause-test <PID_SUB2> 2"
      ;;
    fase3-filtros)
      echo "[broker1] cd /tmp && $RUN_SH broker --id broker1 --config $WORK_DIR/f3_broker1.conf"
      echo "[sub1]    cd /tmp && $RUN_SH subscriber --id sub1 --config $WORK_DIR/f3_sub1.conf"
      echo "[pub1]    cd /tmp && $RUN_SH publisher --id pub1 --config $WORK_DIR/f3_pub1.conf"
      ;;
    multibroker)
      echo "[broker1] cd /tmp && $RUN_SH broker --id broker1 --config $WORK_DIR/mb_broker1.conf"
      echo "[broker2] cd /tmp && $RUN_SH broker --id broker2 --config $WORK_DIR/mb_broker2.conf"
      echo "[broker3] cd /tmp && $RUN_SH broker --id broker3 --config $WORK_DIR/mb_broker3.conf"
      echo "[sub1]    cd /tmp && $RUN_SH subscriber --id sub1 --config $WORK_DIR/mb_sub1.conf"
      echo "[pub1]    cd /tmp && $RUN_SH publisher --id pub1 --config $WORK_DIR/mb_pub1.conf"
      ;;
    multibroker-flood)
      echo "[broker1] cd /tmp && TP2_FLOODING=1 $RUN_SH broker --id broker1 --config $WORK_DIR/mb_broker1.conf"
      echo "[broker2] cd /tmp && TP2_FLOODING=1 $RUN_SH broker --id broker2 --config $WORK_DIR/mb_broker2.conf"
      echo "[broker3] cd /tmp && TP2_FLOODING=1 $RUN_SH broker --id broker3 --config $WORK_DIR/mb_broker3.conf"
      echo "[sub1]    cd /tmp && $RUN_SH subscriber --id sub1 --config $WORK_DIR/mb_sub1.conf"
      echo "[pub1]    cd /tmp && $RUN_SH publisher --id pub1 --config $WORK_DIR/mb_pub1.conf"
      ;;
    *)
      echo "Cenário desconhecido: $scenario" >&2
      usage
      exit 1
      ;;
  esac
}

run_in_node() {
  local node="$1"
  shift
  local ctl
  ctl="$(find /tmp/pycore.* -maxdepth 1 -name "$node" 2>/dev/null | head -n 1 || true)"
  if [[ -n "$ctl" ]] && command -v vcmd >/dev/null 2>&1; then
    vcmd -c "$ctl" -- "$@"
  else
    echo "Não encontrei controlo vcmd automático para '$node'. Corre no terminal do nó '$node':" >&2
    printf '  %q ' "$@"; echo "" >&2
    exit 1
  fi
}

loss_on() {
  local node="$1" iface="$2" pct="$3"
  run_in_node "$node" tc qdisc replace dev "$iface" root netem loss "$pct"
  echo "Perda de $pct aplicada em $node:$iface"
}

loss_off() {
  local node="$1" iface="$2"
  run_in_node "$node" tc qdisc del dev "$iface" root 2>/dev/null || true
  echo "Perda removida em $node:$iface"
}

pause_test() {
  local pid="$1" pause_for="$2"
  local pgid
  pgid="$(ps -o pgid= -p "$pid" | tr -d ' ')"
  if [[ -z "$pgid" ]]; then
    echo "PID $pid não encontrado." >&2
    exit 1
  fi
  echo "A enviar SIGSTOP ao grupo de processos PGID=$pgid por ${pause_for}s..."
  kill -STOP -- "-$pgid"
  sleep "$pause_for"
  echo "A enviar SIGCONT ao grupo de processos PGID=$pgid..."
  kill -CONT -- "-$pgid"
}

check_logs() {
  local prefix="$1"
  for f in "$WORK_DIR/${prefix}"*.log; do
    [[ -e "$f" ]] || continue
    local total unique
    total="$(wc -l < "$f" | tr -d ' ')"
    unique="$(awk '{print $3, $4}' "$f" | sort -u | wc -l | tr -d ' ')"
    echo "=== $f ==="
    echo "Linhas totais: $total | Pares <topico> <message_id> únicos: $unique | Duplicados: $((total - unique))"
  done
}

cmd="${1:-}"
case "$cmd" in
  gen-configs) gen_configs ;;
  print-cmds)  shift; print_cmds "${1:-}" ;;
  loss-on)     shift; loss_on "${1:-}" "${2:-}" "${3:-}" ;;
  loss-off)    shift; loss_off "${1:-}" "${2:-}" ;;
  pause-test)  shift; pause_test "${1:-}" "${2:-}" ;;
  check-logs)  shift; check_logs "${1:-}" ;;
  *)           usage; exit 1 ;;
esac