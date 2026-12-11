#!/usr/bin/env bash
# Suite interativa de testes por fases para a topologia CORE do TP2.
# Separa a execução em 3 papéis (broker, sub, pub) + controlador de barreira.
set -uo pipefail
umask 000

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
RUN_SH="${RUN_SH:-$SCRIPT_DIR/run.sh}"
SYNC_DIR="${SYNC_DIR:-/tmp/tp2_core_suite}"
LOG_DIR="$SYNC_DIR/logs"
CONF_DIR="$SYNC_DIR/confs"
READY_DIR="$SYNC_DIR/ready"
STAGE_DIR="$SYNC_DIR/stage"
DONE_DIR="$SYNC_DIR/done"

GREEN='\033[0;32m'
YELLOW='\033[1;33m'
CYAN='\033[0;36m'
RED='\033[0;31m'
BOLD='\033[1m'
NC='\033[0m'

# Endereços fixos da topologia CORE (Tabela 2 do enunciado)
IP_B1="10.0.3.20"
IP_B2="10.0.4.20"
IP_B3="10.0.5.20"
IP_S1="10.0.2.31"
IP_S2="10.0.2.32"
IP_P1="10.0.1.10"

mkdir -p "$LOG_DIR" "$CONF_DIR" "$READY_DIR" "$STAGE_DIR" "$DONE_DIR"

usage() {
  cat <<EOF
Uso:
  $0 broker [broker1|broker2|broker3]   Arranca worker de broker e espera na barreira
  $0 sub    [sub1|sub2]                 Arranca worker de subscritor e espera na barreira
  $0 pub    [pub1]                      Arranca worker de publicador e espera na barreira
  $0 control                            Controlador passo a passo (barreira + validação)
  $0 auto                               Lança todos os nós no CORE via vcmd e abre o control
  $0 reset                              Limpa estado antigo em $SYNC_DIR

Nota: dentro dos nós CORE, o nome do nó (ex.: broker1, sub1, pub1) é detetado
automaticamente pelo IP da interface caso seja omitido.
EOF
}

# Normaliza aliases curtos (b1 -> broker1, s1 -> sub1, p1 -> pub1)
normalize_node() {
  case "${1:-}" in
    b1|broker1) echo "broker1" ;;
    b2|broker2) echo "broker2" ;;
    b3|broker3) echo "broker3" ;;
    s1|sub1)    echo "sub1" ;;
    s2|sub2)    echo "sub2" ;;
    p1|pub1)    echo "pub1" ;;
    *)          echo "${1:-}" ;;
  esac
}

# Deteta automaticamente qual o nó CORE a partir dos IPs locais ou hostname
detect_node() {
  local role="$1"
  local ips
  ips="$(ip -o -4 addr show 2>/dev/null | awk '{split($4,a,"/"); print a[1]}')"
  case "$role" in
    broker)
      grep -Fxq "$IP_B1" <<<"$ips" && { echo "broker1"; return; }
      grep -Fxq "$IP_B2" <<<"$ips" && { echo "broker2"; return; }
      grep -Fxq "$IP_B3" <<<"$ips" && { echo "broker3"; return; }
      ;;
    sub)
      grep -Fxq "$IP_S1" <<<"$ips" && { echo "sub1"; return; }
      grep -Fxq "$IP_S2" <<<"$ips" && { echo "sub2"; return; }
      ;;
    pub)
      grep -Fxq "$IP_P1" <<<"$ips" && { echo "pub1"; return; }
      ;;
  esac
  local h
  h="$(hostname 2>/dev/null || true)"
  case "$h" in
    broker1|broker2|broker3|sub1|sub2|pub1) echo "$h"; return ;;
  esac
  echo ""
}

find_pycore_dir() {
  local d
  for d in /tmp/pycore.*; do
    if [[ -d "$d" && -S "$d/broker1" ]]; then
      echo "$d"
      return 0
    fi
  done
  return 1
}

vcmd_node() {
  local node="$1"; shift
  local pdir
  pdir="$(find_pycore_dir 2>/dev/null || true)"
  if [[ -n "$pdir" && -S "$pdir/$node" ]] && command -v vcmd >/dev/null 2>&1; then
    vcmd -c "$pdir/$node" -- "$@"
    return $?
  fi
  return 1
}

wait_for_stage() {
  local run_key="$1" target="$2" timeout_s="${3:-15}"
  local elapsed=0
  while [[ ! -f "$STAGE_DIR/${run_key}_${target}.up" ]]; do
    sleep 0.1
    elapsed=$((elapsed + 1))
    if [[ "$elapsed" -ge $((timeout_s * 10)) ]]; then
      echo -e "${RED}[AVISO] Timeout à espera de $target ($run_key)${NC}" >&2
      return 1
    fi
  done
  return 0
}

mark_stage_up() {
  local run_key="$1" name="$2"
  touch "$STAGE_DIR/${run_key}_${name}.up"
}

# =============================================================================
# GERAÇÃO DOS FICHEIROS .CONF PARA TODAS AS FASES
# =============================================================================
generate_all_configs() {
  rm -f "$CONF_DIR"/*.conf

  # --- T1: Fase 1 — Handshake TCP->UDP + entrega ponta-a-ponta ---
  cat > "$CONF_DIR/t1_broker1.conf" <<EOF
bind = $IP_B1
control_port = 7100
data_port = 7101
duration = 16
evict_after = 5
EOF
  cat > "$CONF_DIR/t1_sub1.conf" <<EOF
broker_control = $IP_B1:7100
log = $LOG_DIR/t1_sub1.log
duration = 14
subscribe = north/* qos=1
EOF
  cat > "$CONF_DIR/t1_pub1.conf" <<EOF
broker_control = $IP_B1:7100
log = $LOG_DIR/t1_pub1.log
start_after = 1
drain = 4
publish = north/station7/temperature qos=1 count=10 rate=2
EOF

  # --- T2: Fase 2 — Perda de pacotes + Selective Repeat + G1 ---
  cat > "$CONF_DIR/t2_broker1.conf" <<EOF
bind = $IP_B1
control_port = 7200
data_port = 7201
duration = 20
evict_after = 5
EOF
  cat > "$CONF_DIR/t2_sub1.conf" <<EOF
broker_control = $IP_B1:7200
log = $LOG_DIR/t2_sub1.log
duration = 18
subscribe = north/station7/temperature qos=1
EOF
  cat > "$CONF_DIR/t2_pub1.conf" <<EOF
broker_control = $IP_B1:7200
log = $LOG_DIR/t2_pub1.log
start_after = 1
drain = 8
publish = north/station7/temperature qos=1 count=40 rate=30
EOF

  # --- T3: Fase 2/3 — Perda de pacotes + Selective Repeat + G2 ---
  cat > "$CONF_DIR/t3_broker1.conf" <<EOF
bind = $IP_B1
control_port = 7210
data_port = 7211
duration = 20
evict_after = 5
EOF
  cat > "$CONF_DIR/t3_sub1.conf" <<EOF
broker_control = $IP_B1:7210
log = $LOG_DIR/t3_sub1.log
duration = 18
subscribe = north/station7/temperature qos=2
EOF
  cat > "$CONF_DIR/t3_pub1.conf" <<EOF
broker_control = $IP_B1:7210
log = $LOG_DIR/t3_pub1.log
start_after = 1
drain = 8
publish = north/station7/temperature qos=2 count=40 rate=30
EOF

  # --- T4: Fase 2/3 — SIGSTOP > evict_after (sub1) vs < evict_after (sub2) ---
  cat > "$CONF_DIR/t4_broker1.conf" <<EOF
bind = $IP_B1
control_port = 7300
data_port = 7301
duration = 28
evict_after = 5
EOF
  cat > "$CONF_DIR/t4_sub1.conf" <<EOF
broker_control = $IP_B1:7300
log = $LOG_DIR/t4_sub1.log
duration = 25
subscribe = north/station7/temperature qos=2
EOF
  cat > "$CONF_DIR/t4_sub2.conf" <<EOF
broker_control = $IP_B1:7300
log = $LOG_DIR/t4_sub2.log
duration = 25
subscribe = north/station7/temperature qos=2
EOF
  cat > "$CONF_DIR/t4_pub1.conf" <<EOF
broker_control = $IP_B1:7300
log = $LOG_DIR/t4_pub1.log
start_after = 1
drain = 5
publish = north/station7/temperature qos=2 count=20 rate=1
EOF

  # --- T5: Fase 3 — Filtros sobrepostos + Seletividade + at unsubscribe ---
  cat > "$CONF_DIR/t5_broker1.conf" <<EOF
bind = $IP_B1
control_port = 7350
data_port = 7351
duration = 24
evict_after = 5
EOF
  cat > "$CONF_DIR/t5_sub1.conf" <<EOF
broker_control = $IP_B1:7350
log = $LOG_DIR/t5_sub1.log
duration = 21
subscribe = north/* qos=1
subscribe = north/station7/temperature qos=2
at = 9 unsubscribe=north/*
at = 9 unsubscribe=north/station7/temperature
EOF
  cat > "$CONF_DIR/t5_sub2.conf" <<EOF
broker_control = $IP_B1:7350
log = $LOG_DIR/t5_sub2.log
duration = 21
subscribe = south/station1/humidity qos=2
EOF
  cat > "$CONF_DIR/t5_pub1.conf" <<EOF
broker_control = $IP_B1:7350
log = $LOG_DIR/t5_pub1.log
start_after = 1
drain = 4
publish = north/station7/temperature qos=2 count=16 rate=1
EOF

  # --- T6: Fase 4 — Multi-broker (propagação de subscrições + at dinâmico) ---
  cat > "$CONF_DIR/t6_broker1.conf" <<EOF
bind = $IP_B1
control_port = 7401
data_port = 7411
duration = 28
evict_after = 5
peer = $IP_B2:7402
EOF
  cat > "$CONF_DIR/t6_broker2.conf" <<EOF
bind = $IP_B2
control_port = 7402
data_port = 7412
duration = 28
evict_after = 5
peer = $IP_B1:7401
peer = $IP_B3:7403
EOF
  cat > "$CONF_DIR/t6_broker3.conf" <<EOF
bind = $IP_B3
control_port = 7403
data_port = 7413
duration = 28
evict_after = 5
peer = $IP_B2:7402
EOF
  cat > "$CONF_DIR/t6_sub1.conf" <<EOF
broker_control = $IP_B3:7403
log = $LOG_DIR/t6_sub1.log
duration = 25
at = 8 subscribe=north/* qos=2
at = 16 unsubscribe=north/*
EOF
  cat > "$CONF_DIR/t6_pub1.conf" <<EOF
broker_control = $IP_B1:7401
log = $LOG_DIR/t6_pub1.log
start_after = 2
drain = 4
publish = north/station7/temperature qos=2 count=20 rate=1
publish = south/station1/humidity qos=2 count=20 rate=1
EOF

  # --- T7: Fase 4 — Multi-broker em modo TP2_FLOODING=1 (comparação) ---
  cat > "$CONF_DIR/t7_broker1.conf" <<EOF
bind = $IP_B1
control_port = 7501
data_port = 7511
duration = 28
evict_after = 5
peer = $IP_B2:7502
EOF
  cat > "$CONF_DIR/t7_broker2.conf" <<EOF
bind = $IP_B2
control_port = 7502
data_port = 7512
duration = 28
evict_after = 5
peer = $IP_B1:7501
peer = $IP_B3:7503
EOF
  cat > "$CONF_DIR/t7_broker3.conf" <<EOF
bind = $IP_B3
control_port = 7503
data_port = 7513
duration = 28
evict_after = 5
peer = $IP_B2:7502
EOF
  cat > "$CONF_DIR/t7_sub1.conf" <<EOF
broker_control = $IP_B3:7503
log = $LOG_DIR/t7_sub1.log
duration = 25
at = 8 subscribe=north/* qos=2
at = 16 unsubscribe=north/*
EOF
  cat > "$CONF_DIR/t7_pub1.conf" <<EOF
broker_control = $IP_B1:7501
log = $LOG_DIR/t7_pub1.log
start_after = 2
drain = 4
publish = north/station7/temperature qos=2 count=20 rate=1
publish = south/station1/humidity qos=2 count=20 rate=1
EOF
}

# =============================================================================
# LÓGICA DOS WORKERS (DIVIDIDA EM 3 PARTES: BROKER / SUB / PUB)
# =============================================================================
CHILD_PID=""

run_broker_step() {
  local node="$1" step="$2" run_key="$3"
  local conf="$CONF_DIR/${step}_${node}.conf"
  if [[ ! -f "$conf" ]]; then
    echo -e "${CYAN}[$node]${NC} Não participa em $step."
    return 0
  fi

  local errfile="$LOG_DIR/${step}_${node}.err"
  rm -f "$errfile"
  local env_prefix=()
  if [[ "$step" == "t7" ]]; then
    env_prefix=(env TP2_FLOODING=1)
    echo -e "${BOLD}[$node]${NC} A arrancar broker em modo TP2_FLOODING=1 ($step)..."
  else
    echo -e "${BOLD}[$node]${NC} A arrancar broker ($step)..."
  fi

  (cd /tmp && "${env_prefix[@]}" "$RUN_SH" broker --id "$node" --config "$conf") 2>"$errfile" &
  CHILD_PID=$!
  sleep 0.8
  mark_stage_up "$run_key" "$node"
  wait "$CHILD_PID"
  local rc=$?
  CHILD_PID=""
  echo -e "${GREEN}[$node]${NC} Concluiu $step (rc=$rc)."
  return "$rc"
}

run_sub_step() {
  local node="$1" step="$2" run_key="$3"
  local conf="$CONF_DIR/${step}_${node}.conf"
  if [[ ! -f "$conf" ]]; then
    echo -e "${CYAN}[$node]${NC} Não participa em $step."
    return 0
  fi

  # Aguarda o(s) broker(s) deste teste estarem à escuta
  if [[ "$step" == "t6" || "$step" == "t7" ]]; then
    wait_for_stage "$run_key" "broker1" 15
    wait_for_stage "$run_key" "broker2" 15
    wait_for_stage "$run_key" "broker3" 15
  else
    wait_for_stage "$run_key" "broker1" 15
  fi

  rm -f "$LOG_DIR/${step}_${node}.log"
  local errfile="$LOG_DIR/${step}_${node}.err"
  rm -f "$errfile"

  echo -e "${BOLD}[$node]${NC} A arrancar subscriber ($step)..."
  (cd /tmp && exec "$RUN_SH" subscriber --id "$node" --config "$conf") 2>"$errfile" &
  CHILD_PID=$!
  sleep 0.8
  mark_stage_up "$run_key" "$node"

  # No Teste 4 (expulsão): pausa real com SIGSTOP/SIGCONT
  if [[ "$step" == "t4" && "$node" == "sub1" ]]; then
    sleep 4
    echo -e "${YELLOW}[$node]${NC} A enviar SIGSTOP (8s > evict_after=5s -> deve ser expulso)..."
    kill -STOP "$CHILD_PID" 2>/dev/null || true
    sleep 8
    echo -e "${YELLOW}[$node]${NC} A enviar SIGCONT..."
    kill -CONT "$CHILD_PID" 2>/dev/null || true
  elif [[ "$step" == "t4" && "$node" == "sub2" ]]; then
    sleep 5
    echo -e "${YELLOW}[$node]${NC} A enviar SIGSTOP (2s < evict_after=5s -> deve recuperar 100%)..."
    kill -STOP "$CHILD_PID" 2>/dev/null || true
    sleep 2
    echo -e "${YELLOW}[$node]${NC} A enviar SIGCONT..."
    kill -CONT "$CHILD_PID" 2>/dev/null || true
  fi

  wait "$CHILD_PID"
  local rc=$?
  CHILD_PID=""
  echo -e "${GREEN}[$node]${NC} Concluiu $step (rc=$rc)."
  return "$rc"
}

run_pub_step() {
  local node="$1" step="$2" run_key="$3"
  local conf="$CONF_DIR/${step}_${node}.conf"
  if [[ ! -f "$conf" ]]; then
    echo -e "${CYAN}[$node]${NC} Não participa em $step."
    return 0
  fi

  # Aguarda os brokers e subscritores deste teste estarem prontos
  if [[ "$step" == "t6" || "$step" == "t7" ]]; then
    wait_for_stage "$run_key" "broker1" 15
    wait_for_stage "$run_key" "broker2" 15
    wait_for_stage "$run_key" "broker3" 15
    wait_for_stage "$run_key" "sub1" 15
  elif [[ "$step" == "t4" || "$step" == "t5" ]]; then
    wait_for_stage "$run_key" "broker1" 15
    wait_for_stage "$run_key" "sub1" 15
    wait_for_stage "$run_key" "sub2" 15
  else
    wait_for_stage "$run_key" "broker1" 15
    wait_for_stage "$run_key" "sub1" 15
  fi

  rm -f "$LOG_DIR/${step}_${node}.log"
  local errfile="$LOG_DIR/${step}_${node}.err"
  rm -f "$errfile"

  echo -e "${BOLD}[$node]${NC} A arrancar publisher ($step)..."
  (cd /tmp && "$RUN_SH" publisher --id "$node" --config "$conf") 2>"$errfile" &
  CHILD_PID=$!
  wait "$CHILD_PID"
  local rc=$?
  CHILD_PID=""
  echo -e "${GREEN}[$node]${NC} Concluiu $step (rc=$rc)."
  return "$rc"
}

worker_loop() {
  local role="$1" node="$2"
  local ready_file="$READY_DIR/$node"

  cleanup_worker() {
    if [[ -n "$CHILD_PID" ]]; then
      kill -CONT "$CHILD_PID" 2>/dev/null || true
      kill "$CHILD_PID" 2>/dev/null || true
    fi
    rm -f "$ready_file"
  }
  trap cleanup_worker EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM

  printf '%s %s\n' "$$" "$role" > "$ready_file"
  local last_cmd=""
  if [[ -f "$SYNC_DIR/cmd" ]]; then
    last_cmd="$(cat "$SYNC_DIR/cmd" 2>/dev/null || true)"
  fi

  echo -e "${GREEN}[BARREIRA]${NC} Worker ${BOLD}$node${NC} ($role) pronto e à espera do controlador..."
  while true; do
    local cur_cmd=""
    if [[ -f "$SYNC_DIR/cmd" ]]; then
      cur_cmd="$(cat "$SYNC_DIR/cmd" 2>/dev/null || true)"
    fi
    if [[ -n "$cur_cmd" && "$cur_cmd" != "$last_cmd" ]]; then
      last_cmd="$cur_cmd"
      local run_id step
      read -r run_id step <<<"$cur_cmd"
      if [[ "$step" == "QUIT" ]]; then
        echo -e "${CYAN}[$node]${NC} Sinal QUIT recebido. A terminar."
        break
      fi
      local run_key="${run_id}_${step}"
      local rc=0
      case "$role" in
        broker) run_broker_step "$node" "$step" "$run_key" || rc=$? ;;
        sub)    run_sub_step    "$node" "$step" "$run_key" || rc=$? ;;
        pub)    run_pub_step    "$node" "$step" "$run_key" || rc=$? ;;
      esac
      printf '%s\n' "$rc" > "$DONE_DIR/${run_key}_${node}.rc"
      echo -e "${CYAN}[$node]${NC} De volta à barreira — à espera do próximo teste..."
    fi
    sleep 0.2
  done
}

# =============================================================================
# CONTROLADOR INTERATIVO (BARREIRA + PASSO A PASSO + VALIDAÇÃO)
# =============================================================================
prune_dead_workers() {
  local f pid
  for f in "$READY_DIR"/*; do
    [[ -f "$f" ]] || continue
    pid="$(awk '{print $1}' "$f" 2>/dev/null || true)"
    if [[ "$pid" =~ ^[0-9]+$ ]] && ! kill -0 "$pid" 2>/dev/null; then
      rm -f "$f"
    fi
  done
}

apply_netem_l1() {
  echo -e "${YELLOW}[NETEM]${NC} A aplicar delay 60ms + loss 15% nos dois sentidos de L1 (r1:eth0 e r2:eth0)..."
  if vcmd_node r1 tc qdisc replace dev eth0 root netem delay 60ms loss 15% && \
     vcmd_node r2 tc qdisc replace dev eth0 root netem delay 60ms loss 15%; then
    echo -e "${GREEN}[OK]${NC} netem aplicado automaticamente em r1:eth0 e r2:eth0."
    return 0
  fi
  echo -e "${YELLOW}[MANUAL]${NC} Corre estes 2 comandos nos terminais de r1 e r2 antes de continuar:"
  echo "  [r1] tc qdisc replace dev eth0 root netem delay 60ms loss 15%"
  echo "  [r2] tc qdisc replace dev eth0 root netem delay 60ms loss 15%"
  return 1
}

clear_netem_l1() {
  if vcmd_node r1 tc qdisc del dev eth0 root 2>/dev/null || true; then
    vcmd_node r2 tc qdisc del dev eth0 root 2>/dev/null || true
    echo -e "${GREEN}[OK]${NC} netem removido de r1:eth0 e r2:eth0."
  else
    echo -e "${YELLOW}[MANUAL]${NC} Remove o netem em r1 e r2 se o aplicaste à mão:"
    echo "  [r1 / r2] tc qdisc del dev eth0 root"
  fi
}

log_stats() {
  local f="$1"
  if [[ ! -f "$f" ]]; then
    echo "0 0 0"
    return
  fi
  local total unique
  total="$(wc -l < "$f" | tr -d ' ')"
  unique="$(awk '{print $3, $4}' "$f" | sort -u | wc -l | tr -d ' ')"
  echo "$total $unique $((total - unique))"
}

validate_step() {
  local step="$1"
  echo -e "\n${BOLD}--- Resultados de $step ---${NC}"
  case "$step" in
    t1)
      read -r pt pu _ <<<"$(log_stats "$LOG_DIR/t1_pub1.log")"
      read -r st su sd <<<"$(log_stats "$LOG_DIR/t1_sub1.log")"
      echo "  pub1: $pt publicadas | sub1: $st recebidas ($su únicas, $sd dup)"
      if [[ "$pt" -eq 10 && "$su" -eq 10 ]]; then
        echo -e "  ${GREEN}[PASS]${NC} Fase 1: 10/10 entregues ponta-a-ponta."
      else
        echo -e "  ${RED}[FAIL]${NC} Esperadas 10 publicadas e 10 entregues."
      fi
      ;;
    t2)
      read -r pt _ _ <<<"$(log_stats "$LOG_DIR/t2_pub1.log")"
      read -r st su sd <<<"$(log_stats "$LOG_DIR/t2_sub1.log")"
      echo "  pub1: $pt publicadas | sub1 (G1): $st linhas ($su únicas, $sd duplicados)"
      if [[ "$pt" -eq 40 && "$su" -eq 40 ]]; then
        echo -e "  ${GREEN}[PASS]${NC} Fase 2 (G1): 40/40 únicas recuperadas sob perda (duplicados observados: $sd)."
        [[ "$sd" -eq 0 ]] && echo -e "  ${YELLOW}[NOTA]${NC} Por sorte não se perderam ACKs no 2.º salto; se quiseres ver duplicado G1 no log, prime 'r' para repetir."
      else
        echo -e "  ${RED}[FAIL]${NC} Esperadas 40 únicas em sub1 (obteve $su)."
      fi
      ;;
    t3)
      read -r pt _ _ <<<"$(log_stats "$LOG_DIR/t3_pub1.log")"
      read -r st su sd <<<"$(log_stats "$LOG_DIR/t3_sub1.log")"
      echo "  pub1: $pt publicadas | sub1 (G2): $st linhas ($su únicas, $sd duplicados)"
      if [[ "$pt" -eq 40 && "$st" -eq 40 && "$sd" -eq 0 ]]; then
        echo -e "  ${GREEN}[PASS]${NC} Fase 2/3 (G2): 40/40 exatamente uma vez (0 duplicados sob perda)."
      else
        echo -e "  ${RED}[FAIL]${NC} G2 devia ter exatamente 40 linhas e 0 duplicados."
      fi
      ;;
    t4)
      read -r pt _ _ <<<"$(log_stats "$LOG_DIR/t4_pub1.log")"
      read -r s1t s1u _ <<<"$(log_stats "$LOG_DIR/t4_sub1.log")"
      read -r s2t s2u s2d <<<"$(log_stats "$LOG_DIR/t4_sub2.log")"
      local evicted="não"
      grep -q "subscritor inativo sub1" "$LOG_DIR/t4_broker1.err" 2>/dev/null && evicted="sim"
      echo "  pub1: $pt | sub1 (SIGSTOP 8s): $s1u únicas (expulso no broker: $evicted)"
      echo "  sub2 (SIGSTOP 2s): $s2t linhas ($s2u únicas, $s2d dup)"
      if [[ "$evicted" == "sim" && "$s1u" -lt "$pt" && "$s2u" -eq 20 && "$s2d" -eq 0 ]]; then
        echo -e "  ${GREEN}[PASS]${NC} sub1 expulso por evict_after e sub2 recuperou 20/20 sem bloqueio."
      else
        echo -e "  ${RED}[FAIL]${NC} Verifica $LOG_DIR/t4_broker1.err e os logs de sub1/sub2."
      fi
      ;;
    t5)
      read -r pt _ _ <<<"$(log_stats "$LOG_DIR/t5_pub1.log")"
      read -r s1t s1u s1d <<<"$(log_stats "$LOG_DIR/t5_sub1.log")"
      read -r s2t _ _ <<<"$(log_stats "$LOG_DIR/t5_sub2.log")"
      echo "  pub1: $pt | sub1 (sobrepostos + unsub aos 9s): $s1t linhas ($s1u únicas, $s1d dup) | sub2 (outro tópico): $s2t"
      if [[ "$s1u" -ge 3 && "$s1u" -lt "$pt" && "$s1d" -eq 0 && "$s2t" -eq 0 ]]; then
        echo -e "  ${GREEN}[PASS]${NC} Cópia única com filtros sobrepostos, 0 em sub2 e corte após unsubscribe."
      else
        echo -e "  ${RED}[FAIL]${NC} Esperado: sub1 entre 3 e $((pt-1)) com 0 dup, sub2=0."
      fi
      ;;
    t6|t7)
      read -r pt _ _ <<<"$(log_stats "$LOG_DIR/${step}_pub1.log")"
      read -r st su sd <<<"$(log_stats "$LOG_DIR/${step}_sub1.log")"
      local south_cnt
      south_cnt="$(grep -c "south/station1/humidity" "$LOG_DIR/${step}_sub1.log" 2>/dev/null || true)"
      south_cnt="${south_cnt:-0}"
      echo "  pub1: $pt (20 north + 20 south) | sub1 em broker3 (at 8s..16s): $su únicas ($sd dup, south=$south_cnt)"
      echo "  Estatísticas entre brokers (peerStats):"
      for b in broker1 broker2 broker3; do
        grep "stats peer=" "$LOG_DIR/${step}_${b}.err" 2>/dev/null | sed "s/^/    [$b] /"
      done
      if [[ "$su" -ge 4 && "$su" -le 12 && "$sd" -eq 0 && "$south_cnt" -eq 0 ]]; then
        echo -e "  ${GREEN}[PASS]${NC} Multi-broker ($step): entrega a 2 saltos com subscrição/cancelamento dinâmicos."
      else
        echo -e "  ${RED}[FAIL]${NC} Verifica os logs em $LOG_DIR/${step}_*."
      fi
      if [[ "$step" == "t7" && -f "$LOG_DIR/t6_broker1.err" ]]; then
        echo -e "\n${BOLD}=== Comparação Direta: Propagação (t6) vs. Flooding (t7) ===${NC}"
        echo "  [Propagação - t6]"
        grep "stats peer=" "$LOG_DIR/t6_broker1.err" "$LOG_DIR/t6_broker2.err" 2>/dev/null | sed 's/^/    /'
        echo "  [Flooding   - t7]"
        grep "stats peer=" "$LOG_DIR/t7_broker1.err" "$LOG_DIR/t7_broker2.err" 2>/dev/null | sed 's/^/    /'
      fi
      ;;
  esac
}

run_control() {
  local auto_pids=("$@")

  cleanup_control() {
    clear_netem_l1 >/dev/null 2>&1 || true
    # Envia QUIT a todos os workers
    local qid="quit_$$_$(date +%s)"
    printf '%s QUIT\n' "$qid" > "$SYNC_DIR/cmd.tmp.$$"
    mv -f "$SYNC_DIR/cmd.tmp.$$" "$SYNC_DIR/cmd"
    sleep 0.5
    for p in "${auto_pids[@]}"; do
      kill "$p" 2>/dev/null || true
    done
  }
  trap cleanup_control EXIT

  # Pré-compila bin/app uma só vez antes de arrancar os testes
  echo -e "${CYAN}[INIT]${NC} A verificar/compilar bin/app via run.sh..."
  "$RUN_SH" broker --id prebuild --config /dev/null >/dev/null 2>&1 || true
  if [[ ! -x "$SCRIPT_DIR/bin/app" ]]; then
    echo -e "${RED}[ERRO] Falha ao compilar bin/app.${NC}" >&2
    exit 1
  fi
  echo -e "${GREEN}[OK]${NC} bin/app pronto."

  generate_all_configs

  # Tabela dos 7 testes (id | título | nós necessários | dica Wireshark)
  local -a TESTS=(
    "t1|Fase 1: Handshake TCP->UDP e entrega ponta-a-ponta|broker1 sub1 pub1|broker1:eth0 -> (tcp.port == 7100 && tcp.len > 0) || udp.port == 7101"
    "t2|Fase 2: Perda 15% + delay 60ms em L1 (Selective Repeat + G1)|broker1 sub1 pub1|broker1:eth0 -> udp.port == 7201"
    "t3|Fase 2/3: Perda 15% + delay 60ms em L1 (Selective Repeat + G2)|broker1 sub1 pub1|broker1:eth0 -> udp.port == 7211"
    "t4|Fase 2/3: SIGSTOP > evict_after (sub1 expulso) vs < evict_after (sub2)|broker1 sub1 sub2 pub1|broker1:eth0 -> tcp.port == 7300 || udp.port == 7301"
    "t5|Fase 3: Filtros sobrepostos + seletividade + at unsubscribe|broker1 sub1 sub2 pub1|broker1/sub1/sub2 -> (tcp.port == 7350 && tcp.len > 0) || udp.port == 7351"
    "t6|Fase 4: 3 Brokers (propagação de subscrições + at dinâmico)|broker1 broker2 broker3 sub1 pub1|r2:eth1 (L2) e r3:eth0 (L3) -> (tcp.port in {7401,7402,7403} && tcp.len > 0) || udp.port in {7411,7412,7413}"
    "t7|Fase 4: 3 Brokers em modo TP2_FLOODING=1 (comparação)|broker1 broker2 broker3 sub1 pub1|r2:eth1 (L2) e r3:eth0 (L3) -> (tcp.port in {7501,7502,7503} && tcp.len > 0) || udp.port in {7511,7512,7513}"
  )

  local netem_active=0
  local run_counter=0
  local idx=0

  while [[ "$idx" -lt "${#TESTS[@]}" ]]; do
    IFS='|' read -r step title req_nodes ws_hint <<<"${TESTS[$idx]}"

    echo -e "\n========================================================================"
    echo -e "${BOLD}[$((idx + 1))/${#TESTS[@]}] $title${NC}"
    echo -e "  Nós necessários: ${CYAN}$req_nodes${NC}"
    echo -e "  Filtro Wireshark: ${YELLOW}$ws_hint${NC}"
    echo "========================================================================"

    # Gestão automática do netem para T2 e T3
    if [[ "$step" == "t2" || "$step" == "t3" ]]; then
      if [[ "$netem_active" -eq 0 ]]; then
        apply_netem_l1 || true
        netem_active=1
      fi
    elif [[ "$netem_active" -eq 1 ]]; then
      clear_netem_l1
      netem_active=0
    fi

    # Barreira: confirma que todos os workers necessários estão prontos
    while true; do
      prune_dead_workers
      local missing=()
      local ready_list=()
      for n in $req_nodes; do
        if [[ -f "$READY_DIR/$n" ]]; then
          ready_list+=("$n")
        else
          missing+=("$n")
        fi
      done

      if [[ "${#missing[@]}" -eq 0 ]]; then
        echo -e "${GREEN}[BARREIRA OK]${NC} Todos os nós ligados: ${ready_list[*]}"
        break
      fi
      echo -e "${YELLOW}[BARREIRA]${NC} Em falta: ${RED}${missing[*]}${NC} (já prontos: ${ready_list[*]:-nenhum})"
      echo "  Lança os workers em falta nos nós CORE e prime Enter para voltar a verificar (ou 's' para saltar, 'q' para sair):"
      read -r ans
      case "$ans" in
        s|S) idx=$((idx + 1)); continue 2 ;;
        q|Q) return 0 ;;
      esac
    done

    echo -ne "\nPrepara a captura no Wireshark. Prime ${BOLD}[Enter]${NC} para disparar $step (${BOLD}s${NC}=saltar, ${BOLD}r${NC}=repetir anterior, ${BOLD}q${NC}=sair): "
    read -r action
    case "$action" in
      s|S) idx=$((idx + 1)); continue ;;
      r|R) [[ "$idx" -gt 0 ]] && idx=$((idx - 1)); continue ;;
      q|Q) return 0 ;;
    esac

    run_counter=$((run_counter + 1))
    local run_id="r$(date +%s)_${run_counter}"
    local run_key="${run_id}_${step}"

    # Dispara todos os workers na barreira ao mesmo tempo
    printf '%s %s\n' "$run_id" "$step" > "$SYNC_DIR/cmd.tmp.$$"
    mv -f "$SYNC_DIR/cmd.tmp.$$" "$SYNC_DIR/cmd"
    echo -e "${CYAN}[DISPARADO]${NC} A executar $step em: $req_nodes ..."

    # Aguarda todos os nós participantes terminarem este teste
    local wait_t=0
    while true; do
      local pending=()
      for n in $req_nodes; do
        [[ -f "$DONE_DIR/${run_key}_${n}.rc" ]] || pending+=("$n")
      done
      if [[ "${#pending[@]}" -eq 0 ]]; then
        break
      fi
      sleep 0.5
      wait_t=$((wait_t + 1))
      if [[ $((wait_t % 10)) -eq 0 ]]; then
        echo "  ... ainda em curso (${pending[*]})"
      fi
      if [[ "$wait_t" -ge 120 ]]; then
        echo -e "${RED}[TIMEOUT] Nós ainda pendentes: ${pending[*]}${NC}"
        break
      fi
    done

    validate_step "$step"
    echo -e "  Logs guardados em: $LOG_DIR/${step}_*.log"

    echo -ne "\nPara a captura no Wireshark se já terminaste. Prime ${BOLD}[Enter]${NC} para avançar (${BOLD}r${NC}=repetir $step, ${BOLD}q${NC}=sair): "
    read -r post
    case "$post" in
      r|R) continue ;;
      q|Q) return 0 ;;
      *)   idx=$((idx + 1)) ;;
    esac
  done

  if [[ "$netem_active" -eq 1 ]]; then
    clear_netem_l1
  fi
  echo -e "\n${GREEN}${BOLD}Suite completa concluída!${NC} Todos os logs estão em $LOG_DIR."
}

# =============================================================================
# MODO AUTO: LANÇA TODOS OS WORKERS NO CORE VIA VCMD E ABRE O CONTROL
# =============================================================================
run_auto() {
  local pdir
  pdir="$(find_pycore_dir 2>/dev/null || true)"
  if [[ -z "$pdir" ]] || ! command -v vcmd >/dev/null 2>&1; then
    echo -e "${RED}[ERRO] Sessão CORE (/tmp/pycore.*) ou comando 'vcmd' não encontrados.${NC}" >&2
    echo "Inicia a topologia no CORE (botão Start) ou usa o modo manual (broker/sub/pub/control)." >&2
    exit 1
  fi

  rm -rf "$READY_DIR" "$STAGE_DIR" "$DONE_DIR" "$SYNC_DIR/cmd"
  mkdir -p "$READY_DIR" "$STAGE_DIR" "$DONE_DIR"

  echo -e "${CYAN}[AUTO]${NC} Sessão CORE detetada em $pdir. A lançar 6 workers..."
  local pids=()
  local spec role node
  for spec in "broker:broker1" "broker:broker2" "broker:broker3" "sub:sub1" "sub:sub2" "pub:pub1"; do
    role="${spec%%:*}"
    node="${spec##*:}"
    vcmd -c "$pdir/$node" -- bash "$SCRIPT_DIR/$(basename "$0")" "$role" "$node" \
      >"$LOG_DIR/worker_${node}.out" 2>&1 &
    pids+=("$!")
  done

  # Aguarda os 6 workers chegarem à barreira
  local tries=0
  while [[ "$(ls -1 "$READY_DIR" 2>/dev/null | wc -l)" -lt 6 && "$tries" -lt 40 ]]; do
    sleep 0.25
    tries=$((tries + 1))
  done
  echo -e "${GREEN}[AUTO]${NC} Workers registados na barreira: $(ls -1 "$READY_DIR" 2>/dev/null | tr '\n' ' ')"
  run_control "${pids[@]}"
}

# =============================================================================
# ENTRADA PRINCIPAL
# =============================================================================
MODE="${1:-}"
case "$MODE" in
  broker|sub|pub)
    NODE="$(normalize_node "${2:-}")"
    if [[ -z "$NODE" ]]; then
      NODE="$(detect_node "$MODE")"
    fi
    if [[ -z "$NODE" ]]; then
      echo -e "${RED}[ERRO] Não foi possível detetar o nó automaticamente. Indica-o: $0 $MODE <nome>${NC}" >&2
      exit 2
    fi
    worker_loop "$MODE" "$NODE"
    ;;
  control)
    run_control
    ;;
  auto)
    run_auto
    ;;
  reset)
    rm -rf "$SYNC_DIR"
    echo "Estado limpo em $SYNC_DIR."
    ;;
  *)
    usage
    exit 2
    ;;
esac