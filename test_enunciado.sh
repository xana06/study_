#!/usr/bin/env bash
#
# Testes do enunciado do TP2 por categoria, numa só máquina (loopback).
# Baseado nos cenários do core.sh (perda G1/G2, evict, filtros, multibroker),
# mas autónomo: não precisa do CORE nem de IPs fixos.
#
#   ./test_enunciado.sh              corre todas as categorias
#   ./test_enunciado.sh 1 3          só as categorias 1 e 3
#
# Opcionais (os testes que os precisam dão [SKIP] se não existirem):
#   sudo sem password (sudo -n tc)   perda/reordenação UDP com netem em lo (cat. 3)
#   tshark com permissão em lo       verificações na captura de pacotes (cat. 2 e 4)
#   WRAP=1                           burst de 70000 mensagens (wrap-around do Seq)

set -uo pipefail

ROOT_DIR=$(cd "$(dirname "$0")" && pwd)
RUN="$ROOT_DIR/run.sh"
WORK=$(mktemp -d "${TMPDIR:-/tmp}/tp2-enunciado.XXXXXX") || exit 1
GREEN='\033[0;32m'; RED='\033[0;31m'; YELLOW='\033[0;33m'; NC='\033[0m'
PASSED=0; FAILED=0; SKIPPED=0
PIDS=()
NETEM_ON=0
PORT=31000                       # base das portas; cada teste consome 2 (+2 por broker extra)

netem_off() {
    if [ "$NETEM_ON" -eq 1 ]; then
        sudo -n tc qdisc del dev lo root 2>/dev/null
        NETEM_ON=0
    fi
}
cleanup() {
    netem_off
    for p in "${PIDS[@]:-}"; do
        [ -n "$p" ] && { kill -CONT "$p" 2>/dev/null; kill "$p" 2>/dev/null; wait "$p" 2>/dev/null; }
    done
    rm -rf "$WORK"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

log_info() { echo -e "[TEST] $1"; }
pass() { echo -e "${GREEN}[PASS]${NC} $1"; PASSED=$((PASSED + 1)); }
fail() { echo -e "${RED}[FAIL]${NC} $1"; FAILED=$((FAILED + 1)); }
skip() { echo -e "${YELLOW}[SKIP]${NC} $1"; SKIPPED=$((SKIPPED + 1)); }

assert_equal() {   # obtido esperado nome
    if [ "$1" -eq "$2" ]; then pass "$3 (Obtido: $1, Esperado: $2)"; else fail "$3 (Obtido: $1, Esperado: $2)"; fi
}
assert_at_least() { # obtido minimo nome
    if [ "$1" -ge "$2" ]; then pass "$3 (Obtido: $1, Mínimo: $2)"; else fail "$3 (Obtido: $1, Mínimo: $2)"; fi
}
assert_at_most() { # obtido maximo nome
    if [ "$1" -le "$2" ]; then pass "$3 (Obtido: $1, Máximo: $2)"; else fail "$3 (Obtido: $1, Máximo: $2)"; fi
}

# ---------------------------------------------------------------- utilitários
now_ms() { date +%s%3N; }
next_ports() { CP=$PORT; DP=$((PORT + 1)); PORT=$((PORT + 2)); }

# distintos <ficheiro> : message_ids distintos (4.º campo); duplicados <ficheiro>: pares tópico+id repetidos
distintos()   { awk '{print $4}' "$1" 2>/dev/null | sort -u | wc -l | tr -d ' '; }
linhas()      { wc -l < "$1" 2>/dev/null | tr -d ' '; }
duplicados()  { awk '{print $3, $4}' "$1" 2>/dev/null | sort | uniq -d | wc -l | tr -d ' '; }
por_topico()  { awk -v t="$2" '$3 == t {print $4}' "$1" 2>/dev/null | sort -u | wc -l | tr -d ' '; }

# conf_broker <ficheiro> <bind> <cp> <dp> <duration> <evict> [linhas peer...]
conf_broker() {
    local f=$1 bind=$2 cp=$3 dp=$4 dur=$5 ev=$6; shift 6
    { printf 'bind = %s\ncontrol_port = %s\ndata_port = %s\nduration = %s\nevict_after = %s\n' \
        "$bind" "$cp" "$dp" "$dur" "$ev"
      for p in "$@"; do printf 'peer = %s\n' "$p"; done; } > "$f"
}
# conf_sub <ficheiro> <broker_control> <log> <duration> [linhas subscribe/at...]
conf_sub() {
    local f=$1 bc=$2 log=$3 dur=$4; shift 4
    { printf 'broker_control = %s\nlog = %s\nduration = %s\n' "$bc" "$log" "$dur"
      for l in "$@"; do printf '%s\n' "$l"; done; } > "$f"
}
# conf_pub <ficheiro> <broker_control> <log> <start_after> <drain> [linhas publish...]
conf_pub() {
    local f=$1 bc=$2 log=$3 st=$4 dr=$5; shift 5
    { printf 'broker_control = %s\nlog = %s\nstart_after = %s\ndrain = %s\n' "$bc" "$log" "$st" "$dr"
      for l in "$@"; do printf 'publish = %s\n' "$l"; done; } > "$f"
}

# start <papel> <id> <conf> [env=VAL]  -> LAST_PID (stderr+stdout em $WORK/<id>.out)
start() {
    local role=$1 id=$2 conf=$3
    env ${4:+"$4"} "$RUN" "$role" --id "$id" --config "$conf" >"$WORK/$id.out" 2>&1 &
    LAST_PID=$!
    PIDS+=("$LAST_PID")
}
wait_pid() { wait "$1" 2>/dev/null; return $?; }

# Compila uma vez para que o tempo de build não contamine os testes temporizados.
warm_build() { "$RUN" broker --id warm --config /nonexistent >/dev/null 2>&1; }

# Perda/reordenação só de UDP (protocolo IP 17) em lo; precisa de sudo sem password.
netem_udp_on() {   # <opções netem>
    sudo -n true 2>/dev/null || return 1
    sudo -n tc qdisc del dev lo root 2>/dev/null
    sudo -n tc qdisc add dev lo root handle 1: prio bands 3 priomap 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0 &&
    sudo -n tc qdisc add dev lo parent 1:3 handle 30: netem "$@" &&
    sudo -n tc filter add dev lo parent 1: protocol ip prio 1 u32 match ip protocol 17 0xff flowid 1:3 || return 1
    NETEM_ON=1
}

# Captura em lo para $WORK/<nome>.pcap; CAP_PID fica definido. Falha se não houver permissão.
capture_start() {
    command -v tshark >/dev/null 2>&1 || return 1
    tshark -i lo -f "tcp port $2 or udp port $3" -w "$WORK/$1.pcap" -q >/dev/null 2>&1 &
    CAP_PID=$!
    sleep 1.5
    kill -0 "$CAP_PID" 2>/dev/null || return 1
    PIDS+=("$CAP_PID")
}
capture_stop() { kill -INT "$CAP_PID" 2>/dev/null; wait "$CAP_PID" 2>/dev/null; sleep 0.3; }

# ================================================================ cenários
# Cenário base: 1 broker + 1 subscritor + 1 publicador. Variáveis: ver chamadas.
# run_basico <nome> <sub-linhas...> ; usa PUB_LINES, PUB_START, PUB_DRAIN, SUB_DUR, BROK_EV
run_basico() {
    local n=$1; shift
    next_ports
    conf_broker "$WORK/$n.b.conf" 127.0.0.1 $CP $DP $((SUB_DUR + 6)) "${BROK_EV:-5}"
    conf_sub "$WORK/$n.s.conf" "127.0.0.1:$CP" "$WORK/$n.s.log" "$SUB_DUR" "$@"
    conf_pub "$WORK/$n.p.conf" "127.0.0.1:$CP" "$WORK/$n.p.log" "${PUB_START:-1}" "${PUB_DRAIN:-4}" "${PUB_LINES[@]}"
    start broker "$n.b" "$WORK/$n.b.conf"; PB=$LAST_PID; sleep 1
    start subscriber "$n.s" "$WORK/$n.s.conf"; PS=$LAST_PID; sleep 1
    start publisher "$n.p" "$WORK/$n.p.conf"; PP=$LAST_PID
    T_START=$(now_ms)
    wait_pid "$PP"; PUB_RC=$?; T_END=$(now_ms)
    sleep 1.5
    kill "$PS" "$PB" 2>/dev/null; wait "$PS" "$PB" 2>/dev/null
}

# ============================================================ 1. contrato
cat1() {
    log_info "=== 1. Contrato de execução, arranque e terminação ==="
    warm_build

    log_info "1.1 Execução a partir de outra diretoria, com --config e log absolutos..."
    next_ports
    conf_broker "$WORK/c11.b.conf" 127.0.0.1 $CP $DP 10 5
    conf_sub "$WORK/c11.s.conf" "127.0.0.1:$CP" "$WORK/c11.s.log" 6 "subscribe = north/* qos=1"
    conf_pub "$WORK/c11.p.conf" "127.0.0.1:$CP" "$WORK/c11.p.log" 0 3 "north/station7/temperature qos=1 count=3 rate=5"
    ( cd /tmp && "$RUN" broker --id c11b --config "$WORK/c11.b.conf" >/dev/null 2>&1 ) & PIDS+=($!); local pb=$!
    sleep 1
    ( cd /tmp && "$RUN" subscriber --id c11s --config "$WORK/c11.s.conf" >/dev/null 2>&1 ) & PIDS+=($!); local ps=$!
    sleep 1
    ( cd /tmp && "$RUN" publisher --id c11p --config "$WORK/c11.p.conf" >/dev/null 2>&1 ); local rc=$?
    sleep 1; kill "$pb" "$ps" 2>/dev/null; wait "$pb" "$ps" 2>/dev/null
    assert_equal "$rc" 0 "run.sh fora da raiz: publicador terminou com código 0"
    assert_equal "$(distintos "$WORK/c11.s.log")" 3 "run.sh fora da raiz: 3 entregas no log absoluto"
    [ -x "$RUN" ] && pass "run.sh tem permissão de execução" || fail "run.sh sem permissão de execução"
    if head -1 "$RUN" | grep -q $'\r'; then fail "run.sh tem fins de linha CRLF"; else pass "run.sh tem fins de linha LF"; fi

    log_info "1.2 Arranque simultâneo dos 3 papéis sem recompilação desnecessária..."
    local m0; m0=$(stat -c %Y "$ROOT_DIR/bin/app" 2>/dev/null || stat -f %m "$ROOT_DIR/bin/app")
    PUB_LINES=("north/station7/temperature qos=1 count=3 rate=5"); SUB_DUR=6; PUB_START=0
    next_ports
    conf_broker "$WORK/c12.b.conf" 127.0.0.1 $CP $DP 8 5
    conf_sub "$WORK/c12.s.conf" "127.0.0.1:$CP" "$WORK/c12.s.log" 6 "subscribe = north/* qos=1"
    conf_pub "$WORK/c12.p.conf" "127.0.0.1:$CP" "$WORK/c12.p.log" 1 3 "north/station7/temperature qos=1 count=3 rate=5"
    start broker c12b "$WORK/c12.b.conf"; local b=$LAST_PID
    start subscriber c12s "$WORK/c12.s.conf"; local s=$LAST_PID
    start publisher c12p "$WORK/c12.p.conf"; local p=$LAST_PID
    wait_pid "$p"; sleep 1; kill "$b" "$s" 2>/dev/null; wait "$b" "$s" 2>/dev/null
    local m1; m1=$(stat -c %Y "$ROOT_DIR/bin/app" 2>/dev/null || stat -f %m "$ROOT_DIR/bin/app")
    assert_equal "$m1" "$m0" "Binário não foi recompilado (mtime inalterado)"
    assert_equal "$(distintos "$WORK/c12.s.log")" 3 "Arranque simultâneo: 3 entregas"
    PUB_START=1

    log_info "1.3 Portas dinâmicas: data_port negociado por SubControl..."
    next_ports
    local cp=$((CP + 700)) dp=$((DP + 1300))   # fora do padrão habitual, data_port != control_port+1
    conf_broker "$WORK/c13.b.conf" 127.0.0.1 $cp $dp 8 5
    conf_sub "$WORK/c13.s.conf" "127.0.0.1:$cp" "$WORK/c13.s.log" 6 "subscribe = north/* qos=1"
    conf_pub "$WORK/c13.p.conf" "127.0.0.1:$cp" "$WORK/c13.p.log" 0 3 "north/station7/temperature qos=1 count=4 rate=5"
    start broker c13b "$WORK/c13.b.conf"; b=$LAST_PID; sleep 1
    start subscriber c13s "$WORK/c13.s.conf"; s=$LAST_PID; sleep 1
    start publisher c13p "$WORK/c13.p.conf"; p=$LAST_PID
    wait_pid "$p"; sleep 1; kill "$b" "$s" 2>/dev/null; wait "$b" "$s" 2>/dev/null
    assert_equal "$(distintos "$WORK/c13.s.log")" 4 "data_port arbitrário ($dp): 4 entregas (porta descoberta via TCP)"

    log_info "1.4 start_after e drain..."
    next_ports
    conf_broker "$WORK/c14.b.conf" 127.0.0.1 $CP $DP 14 5
    conf_pub "$WORK/c14.p.conf" "127.0.0.1:$CP" "$WORK/c14.p.log" 3 8 "north/station7/temperature qos=1 count=3 rate=5"
    start broker c14b "$WORK/c14.b.conf"; b=$LAST_PID; sleep 1
    local t0; t0=$(now_ms)
    start publisher c14p "$WORK/c14.p.conf"; p=$LAST_PID
    wait_pid "$p"; local t1; t1=$(now_ms)
    local first; first=$(head -1 "$WORK/c14.p.log" | awk '{print $1}')
    assert_at_least $((first - t0)) 2800 "start_after=3: 1.ª publicação só após ~3 s (ms desde o arranque)"
    assert_at_most $((t1 - t0)) 8000 "drain=8: termina antes do drain máximo quando tudo foi confirmado (ms)"
    kill "$b" 2>/dev/null; wait "$b" 2>/dev/null

    log_info "1.5 duration, SIGTERM, SIGKILL e processos órfãos..."
    next_ports
    conf_broker "$WORK/c15.b.conf" 127.0.0.1 $CP $DP 3 5
    t0=$(now_ms); start broker c15b "$WORK/c15.b.conf"; b=$LAST_PID; wait_pid "$b"; rc=$?
    assert_equal "$rc" 0 "Broker termina com código 0 ao fim de duration"
    assert_at_least $(( $(now_ms) - t0 )) 2500 "Broker respeita duration=3 (não sai antes)"

    next_ports
    conf_broker "$WORK/c15t.b.conf" 127.0.0.1 $CP $DP 30 5
    conf_sub "$WORK/c15t.s.conf" "127.0.0.1:$CP" "$WORK/c15t.s.log" 30 "subscribe = north/* qos=1"
    start broker c15tb "$WORK/c15t.b.conf"; b=$LAST_PID; sleep 1
    start subscriber c15ts "$WORK/c15t.s.conf"; s=$LAST_PID; sleep 1
    kill -TERM "$s" "$b" 2>/dev/null
    local k=0; while kill -0 "$s" 2>/dev/null || kill -0 "$b" 2>/dev/null; do sleep 0.2; k=$((k + 1)); [ $k -gt 25 ] && break; done
    assert_at_most $k 25 "SIGTERM: processos terminam em < 5 s (iterações de 0,2 s)"
    pgrep -f "$ROOT_DIR/bin/app.*c15t" >/dev/null && fail "Restam processos órfãos após SIGTERM" || pass "Sem processos órfãos após SIGTERM"

    log_info "1.6 Formato do registo e flush mesmo com SIGKILL..."
    next_ports
    conf_broker "$WORK/c16.b.conf" 127.0.0.1 $CP $DP 12 5
    conf_sub "$WORK/c16.s.conf" "127.0.0.1:$CP" "$WORK/c16.s.log" 10 "subscribe = north/* qos=1"
    conf_pub "$WORK/c16.p.conf" "127.0.0.1:$CP" "$WORK/c16.p.log" 0 3 "north/station7/temperature qos=1 count=20 rate=5"
    start broker c16b "$WORK/c16.b.conf"; b=$LAST_PID; sleep 1
    start subscriber c16s "$WORK/c16.s.conf"; s=$LAST_PID; sleep 1
    start publisher c16p "$WORK/c16.p.conf"; p=$LAST_PID
    local ref; ref=$(now_ms)
    sleep 1.6
    kill -9 "$p" "$s" 2>/dev/null; wait "$p" "$s" 2>/dev/null
    local lp ls; lp=$(linhas "$WORK/c16.p.log"); ls=$(linhas "$WORK/c16.s.log")
    assert_at_least "$lp" 1 "Publicador com SIGKILL: linhas já em disco (flush por linha)"
    assert_at_least "$ls" 1 "Subscritor com SIGKILL: linhas já em disco (flush por linha)"
    local bad; bad=$(cat "$WORK/c16.p.log" "$WORK/c16.s.log" |
        grep -Ecv '^[0-9]{13} [A-Za-z0-9_.-]+ [a-z0-9_.-]+/[a-z0-9_.-]+/[a-z0-9_.-]+ [^ ]+$')
    assert_equal "$bad" 0 "Todas as linhas seguem '<timestamp_ms> <id> <topico> <message_id>'"
    local ts; ts=$(tail -1 "$WORK/c16.p.log" | awk '{print $1}')
    assert_at_most $(( ts > ref ? ts - ref : ref - ts )) 10000 "timestamp_ms em Unix ms (perto do relógio atual)"
    kill "$b" 2>/dev/null; wait "$b" 2>/dev/null
}

# ============================================================ 2. protocolos
cat2() {
    log_info "=== 2. Protocolos, delimitação e cabeçalho binário ==="
    warm_build

    log_info "2.1 SubControl (TCP) antes do primeiro EventCast (UDP) na captura..."
    next_ports; local cp=$CP dp=$DP
    if capture_start c21 "$cp" "$dp"; then
        PUB_LINES=("north/station7/temperature qos=1 count=3 rate=5"); SUB_DUR=7
        # run_basico usa novas portas; replica manualmente com as da captura
        conf_broker "$WORK/c21.b.conf" 127.0.0.1 $cp $dp 12 5
        conf_sub "$WORK/c21.s.conf" "127.0.0.1:$cp" "$WORK/c21.s.log" 7 "subscribe = north/* qos=1"
        conf_pub "$WORK/c21.p.conf" "127.0.0.1:$cp" "$WORK/c21.p.log" 0 3 "${PUB_LINES[0]}"
        start broker c21b "$WORK/c21.b.conf"; local b=$LAST_PID; sleep 1
        start subscriber c21s "$WORK/c21.s.conf"; local s=$LAST_PID; sleep 1
        start publisher c21p "$WORK/c21.p.conf"; local p=$LAST_PID
        wait_pid "$p"; sleep 1; kill "$b" "$s" 2>/dev/null; wait "$b" "$s" 2>/dev/null
        capture_stop
        local f_tcp f_udp
        f_tcp=$(tshark -r "$WORK/c21.pcap" -Y "tcp.flags.syn==1 && tcp.port==$cp" -T fields -e frame.number 2>/dev/null | head -1)
        f_udp=$(tshark -r "$WORK/c21.pcap" -Y "udp.port==$dp && udp.payload[0]==0x03" -T fields -e frame.number 2>/dev/null | head -1)
        if [ -n "$f_tcp" ] && [ -n "$f_udp" ] && [ "$f_tcp" -lt "$f_udp" ]; then
            pass "Handshake TCP (frame $f_tcp) precede o 1.º EventData UDP (frame $f_udp)"
        else
            fail "Ordem TCP/UDP inesperada (SYN=$f_tcp, EventData=$f_udp)"
        fi
    else
        skip "2.1 captura em lo indisponível (precisa de tshark com permissão em lo)"
    fi

    log_info "2.2 Fragmentação e coalescência TCP (Hello partido byte a byte + 2 mensagens coladas)..."
    if command -v python3 >/dev/null 2>&1; then
        next_ports
        conf_broker "$WORK/c22.b.conf" 127.0.0.1 $CP $DP 10 5
        start broker c22b "$WORK/c22.b.conf"; local b=$LAST_PID; sleep 1
        local out
        out=$(python3 -I - "$CP" <<'PYEND'
import socket, struct, sys, time
port = int(sys.argv[1])
def frame(t, seq, payload): return struct.pack(">BBHHBB", t, 0, seq, len(payload), 0x54, 0) + payload
hello = frame(1, 1, bytes([2, 2]) + b"zz" + struct.pack(">H", 40999))
sub = frame(4, 2, bytes([1, 7]) + b"north/*")
s = socket.create_connection(("127.0.0.1", port))
for b in hello: s.send(bytes([b])); time.sleep(0.01)        # fragmentado byte a byte
s.settimeout(3)
r = s.recv(64)
ok_hello = len(r) >= 8 and r[0] == 2 and r[1] == 0
s.send(sub + frame(5, 3, bytes([7]) + b"north/*"))            # duas mensagens coladas num segmento
got = b""
try:
    while len(got) < 16:
        d = s.recv(64)
        if not d: break
        got += d
except Exception: pass
ok_two = len(got) >= 16 and got[0] == 2 and got[1] == 0 and got[8] == 2 and got[9] == 0
print(int(ok_hello), int(ok_two))
PYEND
)
        assert_equal "${out%% *}" 1 "Hello fragmentado byte a byte é aceite (Resp OK)"
        assert_equal "${out##* }" 1 "Subscribe+Unsubscribe coalescidos: 2 respostas OK"
        kill "$b" 2>/dev/null; wait "$b" 2>/dev/null
    else
        skip "2.2 requer python3"
    fi

    log_info "2.3 Cabeçalhos truncados/inválidos (TCP e UDP): o broker sobrevive e continua a servir..."
    if command -v python3 >/dev/null 2>&1; then
        next_ports
        conf_broker "$WORK/c23.b.conf" 127.0.0.1 $CP $DP 14 5
        conf_sub "$WORK/c23.s.conf" "127.0.0.1:$CP" "$WORK/c23.s.log" 12 "subscribe = north/* qos=1"
        conf_pub "$WORK/c23.p.conf" "127.0.0.1:$CP" "$WORK/c23.p.log" 4 3 "north/station7/temperature qos=1 count=5 rate=5"
        start broker c23b "$WORK/c23.b.conf"; local b=$LAST_PID; sleep 1
        start subscriber c23s "$WORK/c23.s.conf"; local s=$LAST_PID; sleep 1
        start publisher c23p "$WORK/c23.p.conf"; local p=$LAST_PID
        python3 -I - "$CP" "$DP" <<'PYEND'
import socket, struct, sys
cp, dp = int(sys.argv[1]), int(sys.argv[2])
# TCP: magic inválido, cabeçalho truncado, PayloadLen acima do máximo
for junk in (b"\x01\x00\x00\x01\x00\x00\x99\x00", b"\x01\x00\x00", struct.pack(">BBHHBB", 1, 0, 1, 60000, 0x54, 0)):
    s = socket.create_connection(("127.0.0.1", cp)); s.send(junk); s.close()
# UDP: truncado, magic errado, PayloadLen incoerente, Flags inválidas, lixo
u = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
for d in (b"\x03", b"\x03\x01\x00\x00\x00\x05\x99\x00hello", struct.pack(">BBHHBB", 3, 1, 0, 100, 0x54, 0) + b"abc",
          struct.pack(">BBHHBB", 3, 9, 0, 0, 0x54, 0), b"\xff" * 300, b""):
    u.sendto(d, ("127.0.0.1", dp))
PYEND
        kill -0 "$b" 2>/dev/null && pass "Broker sobreviveu a tramas TCP/UDP malformadas" || fail "Broker morreu com tramas malformadas"
        wait_pid "$p"; sleep 1.5; kill "$b" "$s" 2>/dev/null; wait "$b" "$s" 2>/dev/null
        assert_equal "$(distintos "$WORK/c23.s.log")" 5 "Entregas normais depois das tramas malformadas"
    else
        skip "2.3 requer python3"
    fi

    log_info "2.4 Wrap-around de Seq (> 65536 datagramas por salto) — opcional (WRAP=1)..."
    if [ "${WRAP:-0}" = 1 ]; then
        PUB_LINES=("north/station7/temperature qos=1 count=70000 rate=20000"); SUB_DUR=40; PUB_START=1; PUB_DRAIN=20; BROK_EV=20
        run_basico c24 "subscribe = north/* qos=1"
        assert_equal "$(distintos "$WORK/c24.s.log")" 70000 "Wrap-around do Seq: 70000 mensagens distintas entregues"
        PUB_START=1; PUB_DRAIN=4; BROK_EV=5
    else
        skip "2.4 (corre com WRAP=1; o wrap-around também é coberto pelos testes unitários de SeqDiff)"
    fi
}

# ============================================================ 3. fiabilidade
loss_case() {   # <nome> <qos> <netem opts...>
    local n=$1 q=$2; shift 2
    PUB_LINES=("north/station7/temperature qos=$q count=40 rate=10"); SUB_DUR=14; PUB_START=1; PUB_DRAIN=8; BROK_EV=8
    netem_udp_on "$@" || { skip "$n requer sudo sem password para tc netem em lo"; return; }
    run_basico "$n" "subscribe = north/station7/temperature qos=$q"
    netem_off
    LOSS_DIST=$(distintos "$WORK/$n.s.log"); LOSS_LINES=$(linhas "$WORK/$n.s.log"); LOSS_DUP=$(duplicados "$WORK/$n.s.log")
    LOSS_OK=1
}
cat3() {
    log_info "=== 3. Fiabilidade UDP, G1 vs G2 e evict_after ==="
    warm_build

    log_info "3.1 G1 (at-least-once) com 20% de perda + atraso/reordenação..."
    LOSS_OK=0; loss_case c31 1 loss 20% delay 20ms 15ms
    if [ "$LOSS_OK" = 1 ]; then
        assert_equal "$LOSS_DIST" 40 "G1 sob perda: todas as 40 mensagens entregues"
        echo "       (info) linhas=$LOSS_LINES, duplicados registados=$LOSS_DUP — duplicados permitidos em G1"
        assert_at_least "$LOSS_LINES" 40 "G1: nenhuma mensagem em falta no registo"
    fi

    log_info "3.2 G2 (exactly-once no registo) com 20% de perda + reordenação..."
    LOSS_OK=0; loss_case c32 2 loss 20% delay 20ms 15ms
    if [ "$LOSS_OK" = 1 ]; then
        assert_equal "$LOSS_DIST" 40 "G2 sob perda: todas as 40 mensagens entregues"
        assert_equal "$LOSS_DUP" 0 "G2 sob perda: nenhum par <topico> <message_id> repetido"
    fi

    log_info "3.3 Rajada (burst) de 300 mensagens (várias em trânsito, janela deslizante)..."
    PUB_LINES=("north/station7/temperature qos=1 count=300 rate=300"); SUB_DUR=14; PUB_START=1; PUB_DRAIN=8; BROK_EV=8
    run_basico c33 "subscribe = north/station7/temperature qos=1"
    assert_equal "$PUB_RC" 0 "Rajada: publicador terminou com código 0"
    assert_equal "$(distintos "$WORK/c33.s.log")" 300 "Rajada: 300 mensagens distintas entregues"
    local span=$(( T_END - T_START ))
    assert_at_most "$span" 6000 "Rajada de 300 msg a 300/s concluída sem stop-and-wait (ms: $span)"
    PUB_DRAIN=4; BROK_EV=5

    log_info "3.4 SIGSTOP < evict_after (recupera) vs > evict_after (expulso, sem entrega posterior)..."
    next_ports
    conf_broker "$WORK/c34.b.conf" 127.0.0.1 $CP $DP 26 3
    conf_sub "$WORK/c34.s1.conf" "127.0.0.1:$CP" "$WORK/c34.s1.log" 22 "subscribe = north/station7/temperature qos=2"
    conf_sub "$WORK/c34.s2.conf" "127.0.0.1:$CP" "$WORK/c34.s2.log" 22 "subscribe = north/station7/temperature qos=2"
    conf_pub "$WORK/c34.p.conf" "127.0.0.1:$CP" "$WORK/c34.p.log" 1 5 "north/station7/temperature qos=2 count=16 rate=1"
    start broker c34b "$WORK/c34.b.conf"; local b=$LAST_PID; sleep 1
    start subscriber c34s1 "$WORK/c34.s1.conf"; local s1=$LAST_PID
    start subscriber c34s2 "$WORK/c34.s2.conf"; local s2=$LAST_PID; sleep 1
    start publisher c34p "$WORK/c34.p.conf"; local p=$LAST_PID
    sleep 3
    kill -STOP "$s1" 2>/dev/null; kill -STOP "$s2" 2>/dev/null
    sleep 1.5; kill -CONT "$s2" 2>/dev/null          # s2: pausa curta (1,5 s < 3 s)
    sleep 6.5; kill -CONT "$s1" 2>/dev/null          # s1: pausa longa (8 s > 3 s)
    wait_pid "$p"; sleep 3
    kill "$b" "$s1" "$s2" 2>/dev/null; wait "$b" "$s1" "$s2" 2>/dev/null
    assert_equal "$(distintos "$WORK/c34.s2.log")" 16 "Pausa curta: subscritor recupera todas as 16 mensagens"
    assert_at_most "$(distintos "$WORK/c34.s1.log")" 6 "Pausa longa: subscritor expulso não recebe as mensagens posteriores"
    grep -qi "evict\|expuls" "$WORK/c34b.out" && pass "Broker registou a expulsão no stderr" || skip "Mensagem de expulsão não encontrada no stderr (informativo)"
}

# ============================================================ 4. tópicos / fan-out
cat4() {
    log_info "=== 4. Tópicos, filtros, fan-out e independência ==="
    warm_build

    log_info "4.1 Correspondência de tópicos e wildcard no fim..."
    next_ports
    conf_broker "$WORK/c41.b.conf" 127.0.0.1 $CP $DP 14 5
    conf_sub "$WORK/c41.a.conf" "127.0.0.1:$CP" "$WORK/c41.a.log" 10 "subscribe = north/station7/temperature qos=1"
    conf_sub "$WORK/c41.b2.conf" "127.0.0.1:$CP" "$WORK/c41.b2.log" 10 "subscribe = north/station7/* qos=1"
    conf_sub "$WORK/c41.c.conf" "127.0.0.1:$CP" "$WORK/c41.c.log" 10 "subscribe = north/* qos=1"
    conf_pub "$WORK/c41.p.conf" "127.0.0.1:$CP" "$WORK/c41.p.log" 1 4 \
        "north/station7/temperature qos=1 count=3 rate=5" "north/station7/humidity qos=1 count=3 rate=5" \
        "north/station2/temperature qos=1 count=3 rate=5" "east/station1/temperature qos=1 count=3 rate=5" \
        "south/station1/humidity qos=1 count=3 rate=5"
    start broker c41b "$WORK/c41.b.conf"; local b=$LAST_PID; sleep 1
    start subscriber c41a "$WORK/c41.a.conf"; local sa=$LAST_PID
    start subscriber c41b "$WORK/c41.b2.conf"; local sb=$LAST_PID
    start subscriber c41c "$WORK/c41.c.conf"; local sc=$LAST_PID; sleep 1
    start publisher c41p "$WORK/c41.p.conf"; local p=$LAST_PID
    wait_pid "$p"; sleep 1.5; kill "$b" "$sa" "$sb" "$sc" 2>/dev/null; wait "$b" "$sa" "$sb" "$sc" 2>/dev/null
    assert_equal "$(distintos "$WORK/c41.a.log")" 3 "Filtro exato: 3 mensagens"
    assert_equal "$(distintos "$WORK/c41.b2.log")" 6 "Filtro north/station7/*: 6 mensagens"
    assert_equal "$(distintos "$WORK/c41.c.log")" 9 "Filtro north/*: 9 mensagens"
    local leak; leak=$(cat "$WORK"/c41.[abc].log | grep -Ec ' (east|south)/')
    assert_equal "$leak" 0 "Tópicos east/* e south/* nunca entregues"

    log_info "4.2 Filtros sobrepostos no mesmo subscritor (qos diferentes) — 1 entrega por publicação..."
    next_ports; local cp=$CP dp=$DP
    local cap=0; capture_start c42 "$cp" "$dp" && cap=1
    conf_broker "$WORK/c42.b.conf" 127.0.0.1 $cp $dp 14 5
    conf_sub "$WORK/c42.s.conf" "127.0.0.1:$cp" "$WORK/c42.s.log" 10 \
        "subscribe = north/station7/temperature qos=2" "subscribe = north/station7/* qos=1"
    conf_pub "$WORK/c42.p.conf" "127.0.0.1:$cp" "$WORK/c42.p.log" 1 4 "north/station7/temperature qos=2 count=6 rate=5"
    start broker c42b "$WORK/c42.b.conf"; b=$LAST_PID; sleep 1
    start subscriber c42s "$WORK/c42.s.conf"; local s=$LAST_PID; sleep 1
    start publisher c42p "$WORK/c42.p.conf"; p=$LAST_PID
    wait_pid "$p"; sleep 1.5; kill "$b" "$s" 2>/dev/null; wait "$b" "$s" 2>/dev/null
    assert_equal "$(linhas "$WORK/c42.s.log")" 6 "Sobrepostos: exatamente 6 linhas (sem cópias duplicadas)"
    assert_equal "$(duplicados "$WORK/c42.s.log")" 0 "Sobrepostos: nenhum par repetido (qos efetivo 2)"
    if [ "$cap" = 1 ]; then
        capture_stop
        local n; n=$(tshark -r "$WORK/c42.pcap" -Y "udp.srcport==$dp && udp.payload[0]==0x03" 2>/dev/null | wc -l | tr -d ' ')
        assert_equal "$n" 6 "Captura: 6 EventData do broker ao subscritor (a desduplicação poupou datagramas)"
    else
        skip "4.2 verificação na captura indisponível (tshark/permissões)"
    fi

    log_info "4.3 Cancelamento de subscrição (at ... unsubscribe=...)..."
    PUB_LINES=("north/station7/temperature qos=1 count=10 rate=1"); SUB_DUR=14; PUB_START=1; PUB_DRAIN=3
    # o subscritor arranca ~1 s antes do publicador: at=5 corta cerca de metade
    run_basico c43 "subscribe = north/* qos=1" "at = 5 unsubscribe=north/*"
    local got; got=$(distintos "$WORK/c43.s.log")
    assert_at_least "$got" 1 "Antes do unsubscribe chegam mensagens"
    assert_at_most "$got" 7 "Depois do unsubscribe deixam de chegar (recebidas: $got/10)"
    local last_ts last_ref; last_ts=$(tail -1 "$WORK/c43.s.log" | awk '{print $1}')
    last_ref=$(tail -1 "$WORK/c43.p.log" | awk '{print $1}')
    assert_at_most "$last_ts" "$last_ref" "Última entrega anterior à última publicação"
    PUB_DRAIN=4

    log_info "4.4 3 publicadores x 6 subscritores; subscritor parado não atrasa os restantes..."
    next_ports
    conf_broker "$WORK/c44.b.conf" 127.0.0.1 $CP $DP 22 15
    local i
    for i in 1 2 3 4 5 6; do
        conf_sub "$WORK/c44.s$i.conf" "127.0.0.1:$CP" "$WORK/c44.s$i.log" 18 "subscribe = north/* qos=1"
    done
    for i in 1 2 3; do
        conf_pub "$WORK/c44.p$i.conf" "127.0.0.1:$CP" "$WORK/c44.p$i.log" 1 4 "north/station$i/temperature qos=1 count=10 rate=5"
    done
    start broker c44b "$WORK/c44.b.conf"; b=$LAST_PID; sleep 1
    local subs=()
    for i in 1 2 3 4 5 6; do start subscriber "c44s$i" "$WORK/c44.s$i.conf"; subs+=("$LAST_PID"); done
    sleep 1
    kill -STOP "${subs[5]}" 2>/dev/null                    # sub6 parado
    local pps=()
    for i in 1 2 3; do start publisher "c44p$i" "$WORK/c44.p$i.conf"; pps+=("$LAST_PID"); done
    for p in "${pps[@]}"; do wait_pid "$p"; done
    sleep 1
    local ok=1
    for i in 1 2 3 4 5; do [ "$(distintos "$WORK/c44.s$i.log")" -eq 30 ] || ok=0; done
    [ "$ok" = 1 ] && pass "Subscritores ativos 1-5 receberam as 30 mensagens com sub6 parado" \
                   || fail "Algum subscritor ativo não recebeu 30 mensagens com sub6 parado"
    assert_equal "$(linhas "$WORK/c44.s6.log")" 0 "sub6 (parado) ainda não registou nada"
    kill -CONT "${subs[5]}" 2>/dev/null; sleep 3
    assert_equal "$(distintos "$WORK/c44.s6.log")" 30 "sub6 recupera as 30 mensagens após SIGCONT (< evict_after)"
    kill "$b" "${subs[@]}" 2>/dev/null; wait "$b" "${subs[@]}" 2>/dev/null
}

# ============================================================ 5. multi-broker
mb_conf() {   # <prefixo> <duration> -> b1-b2-b3 em 127.0.0.{1,2,3}; define MB_C1/MB_C3
    local n=$1 dur=$2
    next_ports; local c1=$CP d1=$DP; next_ports; local c2=$CP d2=$DP; next_ports; local c3=$CP d3=$DP
    conf_broker "$WORK/$n.b1.conf" 127.0.0.1 $c1 $d1 "$dur" 10 "127.0.0.2:$c2"
    conf_broker "$WORK/$n.b2.conf" 127.0.0.2 $c2 $d2 "$dur" 10 "127.0.0.1:$c1" "127.0.0.3:$c3"
    conf_broker "$WORK/$n.b3.conf" 127.0.0.3 $c3 $d3 "$dur" 10 "127.0.0.2:$c2"
    MB_C1=$c1; MB_C3=$c3
}
cat5() {
    log_info "=== 5. Multi-broker (broker1 — broker2 — broker3) ==="
    warm_build

    log_info "5.1 Encaminhamento em linha: pub@broker1, sub@broker3, broker2 intermédio..."
    mb_conf c51 20
    conf_sub "$WORK/c51.s.conf" "127.0.0.3:$MB_C3" "$WORK/c51.s.log" 16 "subscribe = north/* qos=2"
    conf_pub "$WORK/c51.p.conf" "127.0.0.1:$MB_C1" "$WORK/c51.p.log" 1 5 "north/station7/temperature qos=2 count=10 rate=2"
    start broker c51b1 "$WORK/c51.b1.conf"; local b1=$LAST_PID
    start broker c51b2 "$WORK/c51.b2.conf"; local b2=$LAST_PID
    start broker c51b3 "$WORK/c51.b3.conf"; local b3=$LAST_PID; sleep 2
    start subscriber c51s "$WORK/c51.s.conf"; local s=$LAST_PID; sleep 1.5
    start publisher c51p "$WORK/c51.p.conf"; local p=$LAST_PID
    wait_pid "$p"; sleep 2; kill "$s" "$b1" "$b2" "$b3" 2>/dev/null; wait "$s" "$b1" "$b2" "$b3" 2>/dev/null
    assert_equal "$(distintos "$WORK/c51.s.log")" 10 "Linha de 3 brokers: 10 mensagens entregues ponta a ponta"
    assert_equal "$(duplicados "$WORK/c51.s.log")" 0 "Linha de 3 brokers (G2): sem duplicados"

    log_info "5.2 Subscrição tardia (at) em broker distante..."
    mb_conf c52 24
    conf_sub "$WORK/c52.s.conf" "127.0.0.3:$MB_C3" "$WORK/c52.s.log" 20 "at = 8 subscribe=north/* qos=2"
    conf_pub "$WORK/c52.p.conf" "127.0.0.1:$MB_C1" "$WORK/c52.p.log" 1 4 "north/station7/temperature qos=2 count=14 rate=1"
    start broker c52b1 "$WORK/c52.b1.conf"; b1=$LAST_PID
    start broker c52b2 "$WORK/c52.b2.conf"; b2=$LAST_PID
    start broker c52b3 "$WORK/c52.b3.conf"; b3=$LAST_PID; sleep 2
    start subscriber c52s "$WORK/c52.s.conf"; s=$LAST_PID; sleep 1
    start publisher c52p "$WORK/c52.p.conf"; p=$LAST_PID
    wait_pid "$p"; sleep 2; kill "$s" "$b1" "$b2" "$b3" 2>/dev/null; wait "$s" "$b1" "$b2" "$b3" 2>/dev/null
    local got; got=$(distintos "$WORK/c52.s.log")
    assert_at_least "$got" 1 "Subscrição tardia: recebe a partir do momento da subscrição"
    assert_at_most "$got" 12 "Subscrição tardia: não recebe o que foi publicado antes do 'at' ($got/14)"

    log_info "5.3 Custo por ligação: propagação de subscrições vs TP2_FLOODING=1 (sem subscritores interessados)..."
    local mode
    for mode in prop flood; do
        mb_conf "c53$mode" 14
        conf_pub "$WORK/c53$mode.p.conf" "127.0.0.1:$MB_C1" "$WORK/c53$mode.p.log" 1 3 "north/station7/temperature qos=1 count=10 rate=2"
        local fl=""; [ "$mode" = flood ] && fl="TP2_FLOODING=1"
        start broker "c53${mode}b1" "$WORK/c53$mode.b1.conf" "$fl"; b1=$LAST_PID
        start broker "c53${mode}b2" "$WORK/c53$mode.b2.conf" "$fl"; b2=$LAST_PID
        start broker "c53${mode}b3" "$WORK/c53$mode.b3.conf" "$fl"; b3=$LAST_PID; sleep 2
        start publisher "c53${mode}p" "$WORK/c53$mode.p.conf"; p=$LAST_PID
        wait_pid "$p"; sleep 1; kill -TERM "$b1" "$b2" "$b3" 2>/dev/null; wait "$b1" "$b2" "$b3" 2>/dev/null
    done
    # data_sent somado por todas as linhas "stats" dos 3 brokers
    soma() { cat "$WORK"/c53$1b[123].out 2>/dev/null | grep -o 'data_sent=[0-9]*' | cut -d= -f2 | awk '{s+=$1} END {print s+0}'; }
    local dp_prop dp_flood; dp_prop=$(soma prop); dp_flood=$(soma flood)
    echo "       (info) data_sent entre brokers — propagação: $dp_prop | flooding: $dp_flood"
    echo "       linhas stats (propagação):"; grep -h "stats peer" "$WORK"/c53propb[123].out 2>/dev/null | sed 's/^/         /'
    echo "       linhas stats (flooding):";   grep -h "stats peer" "$WORK"/c53floodb[123].out 2>/dev/null | sed 's/^/         /'
    assert_equal "$dp_prop" 0 "Propagação de subscrições: zero datagramas entre brokers sem subscritores"
    assert_at_least "$dp_flood" 10 "Flooding: as publicações atravessam as ligações entre brokers sem subscritores"
}

# ================================================================== main
log_info "A iniciar os testes por categoria do enunciado TP2 (diretoria de trabalho: $WORK)..."
SELECT=("$@"); [ ${#SELECT[@]} -eq 0 ] && SELECT=(1 2 3 4 5)
for c in "${SELECT[@]}"; do
    case "$c" in
        1) cat1 ;; 2) cat2 ;; 3) cat3 ;; 4) cat4 ;; 5) cat5 ;;
        *) echo "Categoria desconhecida: $c (usa 1-5)" >&2; exit 2 ;;
    esac
done

echo "---------------------------------------------------------"
echo -e "Testes Concluídos: ${GREEN}$PASSED Passaram${NC} | ${RED}$FAILED Falharam${NC} | ${YELLOW}$SKIPPED Ignorados${NC}"
echo "---------------------------------------------------------"
[ "$FAILED" -eq 0 ]
