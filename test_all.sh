#!/usr/bin/env bash

# Configuração de cores para a saída
GREEN='\033[0;32m'
RED='\033[0;31m'
NC='\033[0m' # No Color

PASSED=0
FAILED=0

# Garantir limpeza de processos e ficheiros ao sair (mesmo em caso de erro)
cleanup() {
    pkill -f "./bin/app" 2>/dev/null
    rm -rf /tmp/test_*.conf /tmp/test_*.log /tmp/test_tcp_framing_bytes
}
trap cleanup EXIT

log_info() { echo -e "[TEST] $1"; }
assert_at_least() {
    local actual="$1"
    local minimum="$2"
    local test_name="$3"

    if [ "$actual" -ge "$minimum" ]; then
        echo -e "${GREEN}[PASS]${NC} $test_name (Obtido: $actual, Mínimo: $minimum)"
        PASSED=$((PASSED + 1))
    else
        echo -e "${RED}[FAIL]${NC} $test_name (Obtido: $actual, Mínimo: $minimum)"
        FAILED=$((FAILED + 1))
    fi
}
assert_equal() {
    local actual="$1"
    local expected="$2"
    local test_name="$3"
    
    if [ "$actual" -eq "$expected" ]; then
        echo -e "${GREEN}[PASS]${NC} $test_name (Obtido: $actual, Esperado: $expected)"
        PASSED=$((PASSED + 1))
    else
        echo -e "${RED}[FAIL]${NC} $test_name (Obtido: $actual, Esperado: $expected)"
        FAILED=$((FAILED + 1))
    fi
}

log_info "A iniciar a suite de testes automatizados do TP2..."

# ---------------------------------------------------------
# 1. TESTE DE VALIDAÇÃO DE CONFIGURAÇÃO (Erros de sintaxe/chaves)
# ---------------------------------------------------------
log_info "1. Testar rejeição de ficheiro de configuração inválido..."

cat << 'EOF' > /tmp/test_invalid.conf
bind = 127.0.0.1
control_port = 9090
EOF

./run.sh broker --id err_test --config /tmp/test_invalid.conf >/dev/null 2>&1
EXIT_CODE=$?

if [ "$EXIT_CODE" -ne 0 ]; then
    echo -e "${GREEN}[PASS]${NC} Rejeição de configuração incompleta (Código de saída != 0)"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} Rejeição de configuração incompleta (Deveria ter falhado)"
    FAILED=$((FAILED + 1))
fi

# ---------------------------------------------------------
# 2. TESTE FLUXO END-TO-END E FILTRAGEM DE TÓPICOS
# ---------------------------------------------------------
log_info "2. Criar ficheiros de configuração para o Teste End-to-End..."

cat << 'EOF' > /tmp/test_broker.conf
bind = 127.0.0.1
control_port = 9090
data_port = 9091
duration = 30
evict_after = 60
EOF

cat << 'EOF' > /tmp/test_sub1.conf
broker_control = 127.0.0.1:9090
log = /tmp/test_sub1.log
duration = 20
subscribe = north/* qos=1
EOF

cat << 'EOF' > /tmp/test_sub2.conf
broker_control = 127.0.0.1:9090
log = /tmp/test_sub2.log
duration = 20
subscribe = north/station7/temperature qos=1
EOF

cat << 'EOF' > /tmp/test_pub.conf
broker_control = 127.0.0.1:9090
log = /tmp/test_pub.log
start_after = 1
drain = 15
publish = north/station7/temperature qos=1 count=10 rate=2
publish = north/station8/humidity qos=1 count=5 rate=1
EOF

log_info "A executar Broker, Subscritores e Publicador..."

./run.sh broker --id b1 --config /tmp/test_broker.conf &
PID_BROKER=$!
sleep 1

./run.sh subscriber --id s1 --config /tmp/test_sub1.conf &
PID_SUB1=$!

./run.sh subscriber --id s2 --config /tmp/test_sub2.conf &
PID_SUB2=$!
sleep 1

./run.sh publisher --id p1 --config /tmp/test_pub.conf &
PID_PUB=$!

# Aguardar conclusão do publicador
wait $PID_PUB 2>/dev/null

kill $PID_BROKER $PID_SUB1 $PID_SUB2 2>/dev/null
sleep 1

# Validação das métricas nos Logs
PUB_COUNT=$(wc -l < /tmp/test_pub.log 2>/dev/null || echo 0)
SUB1_COUNT=$(wc -l < /tmp/test_sub1.log 2>/dev/null || echo 0)
SUB2_COUNT=$(wc -l < /tmp/test_sub2.log 2>/dev/null || echo 0)

assert_equal "$PUB_COUNT" 15 "Publicador enviou todas as mensagens"
assert_equal "$SUB1_COUNT" 15 "Subscritor 1 (north/*) recebeu 100% das mensagens"
assert_equal "$SUB2_COUNT" 10 "Subscritor 2 (north/station7/temperature) recebeu apenas o seu tópico"

# ---------------------------------------------------------
# 3. TESTE DE SINAIS POSIX (SIGSTOP e SIGCONT)
# ---------------------------------------------------------
log_info "3. Testar resiliência a suspensão de processos (SIGSTOP / SIGCONT)..."

rm -f /tmp/test_sub1.log /tmp/test_pub.log

./run.sh broker --id b1 --config /tmp/test_broker.conf &
sleep 1

./run.sh subscriber --id s1 --config /tmp/test_sub1.conf &
PID_SUB1=$!
sleep 1

# Congelar o subscritor
kill -STOP $PID_SUB1 2>/dev/null

# Disparar o publicador com o subscritor congelado
./run.sh publisher --id p1 --config /tmp/test_pub.conf &
PID_PUB=$!
sleep 2

# Retomar o subscritor
kill -CONT $PID_SUB1 2>/dev/null

wait $PID_PUB 2>/dev/null
sleep 2

pkill -f "./bin/app" 2>/dev/null

# Em G1 (at-least-once) as cópias retransmitidas enquanto o subscritor esteve
# parado podem ser registadas mais de uma vez: conta-se por message_id distinto.
SIG_SUB1_COUNT=$(awk '{print $4}' /tmp/test_sub1.log 2>/dev/null | sort -u | wc -l)
assert_equal "$SIG_SUB1_COUNT" 15 "Subscritor recuperou todas as mensagens após SIGCONT"

# ---------------------------------------------------------
# 4. TESTE DE PORTAS OCUPADAS (TCP e UDP)
# ---------------------------------------------------------
log_info "4. Testar rejeição de portas TCP e UDP já ocupadas..."

cat << 'EOF' > /tmp/test_ports.conf
bind = 127.0.0.1
control_port = 19090
data_port = 19091
duration = 30
evict_after = 60
EOF

./run.sh broker --id ports_owner --config /tmp/test_ports.conf &
PID_PORTS_OWNER=$!
sleep 1

./run.sh broker --id tcp_conflict --config /tmp/test_ports.conf >/dev/null 2>&1 &
PID_TCP_CONFLICT=$!
wait "$PID_TCP_CONFLICT"
TCP_EXIT_CODE=$?
if [ "$TCP_EXIT_CODE" -ne 0 ]; then
    echo -e "${GREEN}[PASS]${NC} Rejeição de porta TCP ocupada"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} Rejeição de porta TCP ocupada (Deveria ter falhado)"
    FAILED=$((FAILED + 1))
fi

cat << 'EOF' > /tmp/test_udp_port.conf
bind = 127.0.0.1
control_port = 19093
data_port = 19091
duration = 30
evict_after = 60
EOF

./run.sh broker --id udp_conflict --config /tmp/test_udp_port.conf >/dev/null 2>&1 &
PID_UDP_CONFLICT=$!
wait "$PID_UDP_CONFLICT"
UDP_EXIT_CODE=$?
if [ "$UDP_EXIT_CODE" -ne 0 ]; then
    echo -e "${GREEN}[PASS]${NC} Rejeição de porta UDP ocupada"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} Rejeição de porta UDP ocupada (Deveria ter falhado)"
    FAILED=$((FAILED + 1))
fi

kill "$PID_PORTS_OWNER" 2>/dev/null
wait "$PID_PORTS_OWNER" 2>/dev/null

# ---------------------------------------------------------
# 5. TESTE DE PUBLICAÇÃO SEM SUBSCRITORES
# ---------------------------------------------------------
log_info "5. Testar publicação sem subscritores correspondentes..."

cat << 'EOF' > /tmp/test_no_subscribers_broker.conf
bind = 127.0.0.1
control_port = 19094
data_port = 19095
duration = 5
evict_after = 60
EOF

cat << 'EOF' > /tmp/test_no_subscribers_sub.conf
broker_control = 127.0.0.1:19094
log = /tmp/test_no_subscribers_sub.log
duration = 3
subscribe = south/station1/temperature qos=1
EOF

cat << 'EOF' > /tmp/test_no_subscribers_pub.conf
broker_control = 127.0.0.1:19094
log = /tmp/test_no_subscribers_pub.log
start_after = 0
drain = 1
publish = north/station7/temperature qos=1 count=1 rate=1
EOF

./run.sh broker --id no_subscribers_broker --config /tmp/test_no_subscribers_broker.conf &
PID_NO_SUBSCRIBERS_BROKER=$!
sleep 1

./run.sh subscriber --id no_subscribers_sub --config /tmp/test_no_subscribers_sub.conf >/dev/null 2>&1 &
PID_NO_SUBSCRIBERS_SUB=$!
sleep 1

./run.sh publisher --id no_subscribers_pub --config /tmp/test_no_subscribers_pub.conf >/dev/null 2>&1 &
PID_NO_SUBSCRIBERS_PUB=$!

wait "$PID_NO_SUBSCRIBERS_PUB"
NO_SUBSCRIBERS_PUB_EXIT_CODE=$?
wait "$PID_NO_SUBSCRIBERS_SUB"
NO_SUBSCRIBERS_SUB_EXIT_CODE=$?
wait "$PID_NO_SUBSCRIBERS_BROKER"
NO_SUBSCRIBERS_BROKER_EXIT_CODE=$?

NO_SUBSCRIBERS_RECEIVED=$(wc -l < /tmp/test_no_subscribers_sub.log 2>/dev/null || echo 0)
if [ "$NO_SUBSCRIBERS_PUB_EXIT_CODE" -eq 0 ] &&
   [ "$NO_SUBSCRIBERS_SUB_EXIT_CODE" -eq 0 ] &&
   [ "$NO_SUBSCRIBERS_BROKER_EXIT_CODE" -eq 0 ] &&
   [ "$NO_SUBSCRIBERS_RECEIVED" -eq 0 ]; then
    echo -e "${GREEN}[PASS]${NC} Publicação sem subscritores não falha nem é entregue indevidamente"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} Publicação sem subscritores causou falha ou entrega indevida"
    FAILED=$((FAILED + 1))
fi

# ---------------------------------------------------------
# 6. TESTE DE DELIMITAÇÃO TCP (fragmentação e coalescência)
# ---------------------------------------------------------
log_info "6. Testar fragmentação e coalescência de mensagens SubControl TCP..."

cat << 'EOF' > /tmp/test_tcp_framing.conf
bind = 127.0.0.1
control_port = 19096
data_port = 19097
duration = 10
evict_after = 60
EOF

./run.sh broker --id tcp_framing --config /tmp/test_tcp_framing.conf &
PID_TCP_FRAMING=$!
sleep 1

# Sem dependência de nc: usa o /dev/tcp do bash.
exec 3<>/dev/tcp/127.0.0.1/19096
{
    # Hello enviado byte a byte para forçar fragmentação TCP.
    printf '\x01'; sleep 0.05
    printf '\x00'; sleep 0.05
    printf '\x00'; sleep 0.05
    printf '\x01'; sleep 0.05
    printf '\x00'; sleep 0.05
    printf '\x06'; sleep 0.05
    printf '\x54'; sleep 0.05
    printf '\x00'; sleep 0.05
    printf '\x02\x02t1\x9c\x40'
    sleep 0.1

    # Dois Subscribe enviados no mesmo bloco para testar coalescência.
    printf '\x04\x00\x00\x02\x00\x09\x54\x00\x01\x07north/*'
    printf '\x04\x00\x00\x03\x00\x1c\x54\x00\x01\x1anorth/station7/temperature'
} >&3
timeout 2 cat <&3 | wc -c > /tmp/test_tcp_framing_bytes
exec 3<&- 3>&-
TCP_FRAMING_BYTES=$(cat /tmp/test_tcp_framing_bytes)
if [ "$TCP_FRAMING_BYTES" -ge 26 ] 2>/dev/null; then
    TCP_FRAMING_EXIT_CODE=0
else
    TCP_FRAMING_EXIT_CODE=1
fi
if [ "$TCP_FRAMING_EXIT_CODE" -eq 0 ]; then
    echo -e "${GREEN}[PASS]${NC} SubControl aceita frames fragmentados e coalescidos"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} SubControl aceita frames fragmentados e coalescidos"
    FAILED=$((FAILED + 1))
fi

kill "$PID_TCP_FRAMING" 2>/dev/null
wait "$PID_TCP_FRAMING" 2>/dev/null

# ---------------------------------------------------------
# 7. TESTE DE ACK E RETRANSMISSÃO APÓS PERDA UDP
# ---------------------------------------------------------
log_info "7. Testar ACK, retransmissão e deduplicação após perda UDP..."

cat << 'EOF' > /tmp/test_ack_broker.conf
bind = 127.0.0.1
control_port = 19098
data_port = 19099
duration = 10
evict_after = 60
EOF

cat << 'EOF' > /tmp/test_ack_sub.conf
broker_control = 127.0.0.1:19098
log = /tmp/test_ack_sub.log
duration = 8
subscribe = north/station7/temperature qos=1
EOF

cat << 'EOF' > /tmp/test_ack_pub.conf
broker_control = 127.0.0.1:19098
log = /tmp/test_ack_pub.log
start_after = 0
drain = 5
publish = north/station7/temperature qos=1 count=1 rate=1
EOF

rm -f /tmp/test_ack_sub.log /tmp/test_ack_pub.log

./run.sh broker --id ack_broker --config /tmp/test_ack_broker.conf &
PID_ACK_BROKER=$!
sleep 1

./run.sh subscriber --id ack_sub --config /tmp/test_ack_sub.conf &
PID_ACK_SUB=$!
sleep 1

# A primeira entrega ocorre enquanto o subscritor está suspenso e perde-se.
kill -STOP "$PID_ACK_SUB" 2>/dev/null
./run.sh publisher --id ack_pub --config /tmp/test_ack_pub.conf &
PID_ACK_PUB=$!
sleep 2

# O broker deve retransmitir até receber o ACK após a retoma.
kill -CONT "$PID_ACK_SUB" 2>/dev/null
wait "$PID_ACK_PUB" 2>/dev/null
sleep 1

kill "$PID_ACK_BROKER" "$PID_ACK_SUB" 2>/dev/null
wait "$PID_ACK_BROKER" "$PID_ACK_SUB" 2>/dev/null

ACK_PUB_COUNT=$(wc -l < /tmp/test_ack_pub.log 2>/dev/null || echo 0)
ACK_SUB_COUNT=$(wc -l < /tmp/test_ack_sub.log 2>/dev/null || echo 0)
ACK_UNIQUE_COUNT=$(awk '{print $4}' /tmp/test_ack_sub.log 2>/dev/null | sort -u | wc -l)
assert_equal "$ACK_PUB_COUNT" 1 "Publicador concluiu após ACK do broker"
assert_at_least "$ACK_SUB_COUNT" 1 "Subscritor recebeu a mensagem retransmitida (G1 admite cópias)"
assert_equal "$ACK_UNIQUE_COUNT" 1 "Retransmissão não produziu mensagens distintas"

# ---------------------------------------------------------
# 8. TESTE DOS NÍVEIS DE QUALIDADE DE SERVIÇO
# ---------------------------------------------------------
log_info "8. Testar G1 (at least once) e G2 (exactly once)..."

cat << 'EOF' > /tmp/test_qos_broker.conf
bind = 127.0.0.1
control_port = 19100
data_port = 19101
duration = 8
evict_after = 60
EOF

cat << 'EOF' > /tmp/test_qos_g1.conf
broker_control = 127.0.0.1:19100
log = /tmp/test_qos_g1.log
duration = 6
subscribe = north/station7/temperature qos=1
EOF

cat << 'EOF' > /tmp/test_qos_g2.conf
broker_control = 127.0.0.1:19100
log = /tmp/test_qos_g2.log
duration = 6
subscribe = north/station7/temperature qos=2
EOF

rm -f /tmp/test_qos_g1.log /tmp/test_qos_g2.log

./run.sh broker --id qos_broker --config /tmp/test_qos_broker.conf &
PID_QOS_BROKER=$!
sleep 1
./run.sh subscriber --id qos_g1 --config /tmp/test_qos_g1.conf &
PID_QOS_G1=$!
./run.sh subscriber --id qos_g2 --config /tmp/test_qos_g2.conf &
PID_QOS_G2=$!
sleep 2

# O mesmo EventCast é enviado duas vezes para simular uma retransmissão.
QOS_PACKET_1='\x03\x02\x00\x01\x00\x37\x54\x00\x1anorth/station7/temperature\x0bduplicate-1\x40\x2e\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01'
QOS_PACKET_2='\x03\x02\x00\x02\x00\x37\x54\x00\x1anorth/station7/temperature\x0bduplicate-1\x40\x2e\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x01'
# (Flags = 2: publicação qos=2; o broker entrega G1 ao subscritor qos=1 e G2 ao qos=2.)
printf "$QOS_PACKET_1" > /dev/udp/127.0.0.1/19101
printf "$QOS_PACKET_2" > /dev/udp/127.0.0.1/19101
sleep 2

kill "$PID_QOS_BROKER" "$PID_QOS_G1" "$PID_QOS_G2" 2>/dev/null
wait "$PID_QOS_BROKER" "$PID_QOS_G1" "$PID_QOS_G2" 2>/dev/null

QOS_G1_COUNT=$(wc -l < /tmp/test_qos_g1.log 2>/dev/null || echo 0)
QOS_G2_COUNT=$(wc -l < /tmp/test_qos_g2.log 2>/dev/null || echo 0)
assert_equal "$QOS_G1_COUNT" 2 "G1 permite duplicados (at least once)"
assert_equal "$QOS_G2_COUNT" 1 "G2 deduplica na aplicação (exactly once)"

# ---------------------------------------------------------
# 9. TESTE DE EXPULSÃO DE SUBSCRITOR INATIVO
# ---------------------------------------------------------
log_info "9. Testar expulsão de subscritor congelado (SIGSTOP > evict_after segundos)..."

cat << 'EOF' > /tmp/test_evict_broker.conf
bind = 127.0.0.1
control_port = 19106
data_port = 19107
duration = 12
evict_after = 3
EOF

cat << 'EOF' > /tmp/test_evict_sub.conf
broker_control = 127.0.0.1:19106
log = /tmp/test_evict_sub.log
duration = 6
subscribe = north/station7/temperature qos=1
EOF

cat << 'EOF' > /tmp/test_evict_pub.conf
broker_control = 127.0.0.1:19106
log = /tmp/test_evict_pub.log
start_after = 0
drain = 5
publish = north/station7/temperature qos=1 count=2 rate=1
EOF

rm -f /tmp/test_evict_sub.log /tmp/test_evict_pub.log

./run.sh broker --id evict_broker --config /tmp/test_evict_broker.conf 2>/tmp/test_evict_broker.log &
PID_EVICT_BROKER=$!
sleep 1
./run.sh subscriber --id evict_sub --config /tmp/test_evict_sub.conf &
PID_EVICT_SUB=$!
sleep 1

kill -STOP "$PID_EVICT_SUB" 2>/dev/null
./run.sh publisher --id evict_pub --config /tmp/test_evict_pub.conf &
PID_EVICT_PUB=$!
sleep 6   # a 1ª entrega ocorre ~1s depois do publicador arrancar; evict_after=3s

# Antes de retomar o subscritor: o broker expulsou-o e fechou a sessão TCP?
EVICT_LOGGED=0
grep -q "subscritor inativo" /tmp/test_evict_broker.log && EVICT_LOGGED=1
EVICT_TCP_OPEN=$(ss -tn state established '( sport = :19106 )' 2>/dev/null | grep -c 127.0.0.1 || true)
if [ "$EVICT_LOGGED" -eq 1 ] && [ "$EVICT_TCP_OPEN" -eq 0 ]; then
    echo -e "${GREEN}[PASS]${NC} Broker expulsou o subscritor e fechou a sessão TCP"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} Expulsão não observada (registo=$EVICT_LOGGED, ligações TCP abertas=$EVICT_TCP_OPEN)"
    FAILED=$((FAILED + 1))
fi
kill -CONT "$PID_EVICT_SUB" 2>/dev/null
wait "$PID_EVICT_PUB" 2>/dev/null
sleep 1

kill "$PID_EVICT_BROKER" "$PID_EVICT_SUB" 2>/dev/null
wait "$PID_EVICT_BROKER" "$PID_EVICT_SUB" 2>/dev/null

# Cópias da 1ª mensagem podem ter ficado em buffer UDP (G1): contam-se ids distintos.
EVICT_SUB_COUNT=$(awk '{print $4}' /tmp/test_evict_sub.log 2>/dev/null | sort -u | wc -l)
if [ "$EVICT_SUB_COUNT" -le 1 ]; then
    echo -e "${GREEN}[PASS]${NC} Subscritor inativo foi removido e perdeu mensagens pendentes"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} Subscritor inativo continuou a receber mensagens após a expulsão"
    FAILED=$((FAILED + 1))
fi

# ---------------------------------------------------------
# 10. ARRANQUE SIMULTÂNEO (bin/ apagado, sem sleeps)
# ---------------------------------------------------------
log_info "10. Testar arranque simultâneo de broker, subscritor e publicador (bin/ apagado)..."

cat << 'EOF2' > /tmp/test_simul_broker.conf
bind = 127.0.0.1
control_port = 19401
data_port = 19402
duration = 9
evict_after = 5
EOF2
cat << 'EOF2' > /tmp/test_simul_sub.conf
broker_control = 127.0.0.1:19401
log = /tmp/test_simul_sub.log
duration = 8
subscribe = a/b/c qos=2
EOF2
cat << 'EOF2' > /tmp/test_simul_pub.conf
broker_control = 127.0.0.1:19401
log = /tmp/test_simul_pub.log
start_after = 1
drain = 3
publish = a/b/c qos=2 count=10 rate=5
EOF2
rm -f /tmp/test_simul_*.log
rm -rf bin/

./run.sh broker --id sb --config /tmp/test_simul_broker.conf >/dev/null 2>&1 &
PID_SB=$!
./run.sh subscriber --config /tmp/test_simul_sub.conf --id ss >/dev/null 2>&1 &
PID_SS=$!
./run.sh publisher --id sp --config /tmp/test_simul_pub.conf >/dev/null 2>&1 &
PID_SP=$!
wait $PID_SB; RC_SB=$?
wait $PID_SS; RC_SS=$?
wait $PID_SP; RC_SP=$?

assert_equal "$((RC_SB + RC_SS + RC_SP))" 0 "Os 3 processos terminaram com código 0 (broker=$RC_SB sub=$RC_SS pub=$RC_SP)"
assert_equal "$(wc -l < /tmp/test_simul_pub.log 2>/dev/null || echo 0)" 10 "Arranque simultâneo: publicador registou 10 mensagens"
assert_equal "$(wc -l < /tmp/test_simul_sub.log 2>/dev/null || echo 0)" 10 "Arranque simultâneo: subscritor recebeu 10 mensagens"

# ---------------------------------------------------------
# 11. TESTE DE FILTROS SOBREPOSTOS (uma cópia por subscritor)
# ---------------------------------------------------------
log_info "11. Testar filtros sobrepostos (uma cópia apenas, QoS mais forte)..."

cat << 'EOF' > /tmp/test_ov_broker.conf
bind = 127.0.0.1
control_port = 19410
data_port = 19411
duration = 10
evict_after = 10
EOF

cat << 'EOF' > /tmp/test_ov_sub.conf
broker_control = 127.0.0.1:19410
log = /tmp/test_ov_sub.log
duration = 7
subscribe = north/* qos=1
subscribe = north/station7/* qos=2
subscribe = north/station7/temperature qos=1
EOF

cat << 'EOF' > /tmp/test_ov_pub.conf
broker_control = 127.0.0.1:19410
log = /tmp/test_ov_pub.log
start_after = 1
drain = 3
publish = north/station7/temperature qos=2 count=8 rate=4
EOF

rm -f /tmp/test_ov_*.log

./run.sh broker --id ov_b --config /tmp/test_ov_broker.conf >/dev/null 2>&1 &
PID_OV_B=$!
./run.sh subscriber --id ov_s --config /tmp/test_ov_sub.conf >/dev/null 2>&1 &
PID_OV_S=$!
./run.sh publisher --id ov_p --config /tmp/test_ov_pub.conf >/dev/null 2>&1 &
PID_OV_P=$!

wait $PID_OV_P 2>/dev/null
sleep 1
kill $PID_OV_B $PID_OV_S 2>/dev/null
wait $PID_OV_B $PID_OV_S 2>/dev/null

OV_SUB_COUNT=$(wc -l < /tmp/test_ov_sub.log 2>/dev/null || echo 0)
assert_equal "$OV_SUB_COUNT" 8 "Filtros sobrepostos: entregue exatamente 1 cópia por publicação"

# ---------------------------------------------------------
# 12. TESTE DE AÇÕES DINÂMICAS 'at' (unsubscribe e subscribe)
# ---------------------------------------------------------
log_info "12. Testar ações dinâmicas 'at' (unsubscribe e subscribe em execução)..."

cat << 'EOF' > /tmp/test_at_broker.conf
bind = 127.0.0.1
control_port = 19420
data_port = 19421
duration = 12
evict_after = 10
EOF

cat << 'EOF' > /tmp/test_at_sub.conf
broker_control = 127.0.0.1:19420
log = /tmp/test_at_sub.log
duration = 9
subscribe = north/station7/humidity qos=2
at = 3 unsubscribe=north/station7/humidity
at = 4 subscribe=north/station7/temperature qos=2
EOF

cat << 'EOF' > /tmp/test_at_pub.conf
broker_control = 127.0.0.1:19420
log = /tmp/test_at_pub.log
start_after = 1
drain = 2
publish = north/station7/humidity qos=2 count=6 rate=1
publish = north/station7/temperature qos=2 count=6 rate=1
EOF

rm -f /tmp/test_at_*.log

./run.sh broker --id at_b --config /tmp/test_at_broker.conf >/dev/null 2>&1 &
PID_AT_B=$!
./run.sh subscriber --id at_s --config /tmp/test_at_sub.conf >/dev/null 2>&1 &
PID_AT_S=$!
./run.sh publisher --id at_p --config /tmp/test_at_pub.conf >/dev/null 2>&1 &
PID_AT_P=$!

wait $PID_AT_P 2>/dev/null
wait $PID_AT_S 2>/dev/null
kill $PID_AT_B 2>/dev/null
wait $PID_AT_B 2>/dev/null

AT_HUM=$(grep -c "north/station7/humidity" /tmp/test_at_sub.log 2>/dev/null || true)
AT_TEMP=$(grep -c "north/station7/temperature" /tmp/test_at_sub.log 2>/dev/null || true)
AT_HUM=${AT_HUM:-0}
AT_TEMP=${AT_TEMP:-0}
if [ "$AT_HUM" -ge 1 ] && [ "$AT_HUM" -le 4 ]; then
    echo -e "${GREEN}[PASS]${NC} at unsubscribe interrompeu humidity a meio (Recebidas: $AT_HUM/6)"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} at unsubscribe não interrompeu humidity a meio (Recebidas: $AT_HUM/6)"
    FAILED=$((FAILED + 1))
fi
if [ "$AT_TEMP" -ge 1 ] && [ "$AT_TEMP" -le 4 ]; then
    echo -e "${GREEN}[PASS]${NC} at subscribe ativou temperature a meio (Recebidas: $AT_TEMP/6)"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} at subscribe não ativou temperature a meio (Recebidas: $AT_TEMP/6)"
    FAILED=$((FAILED + 1))
fi

# ---------------------------------------------------------
# 13. TESTE MULTI-BROKER (3 brokers em linha: b1 — b2 — b3)
# ---------------------------------------------------------
log_info "13. Testar 3 brokers em linha (b1 — b2 — b3) com peer simétrico e seletividade..."

cat << 'EOF' > /tmp/test_mb_b1.conf
bind = 127.0.0.1
control_port = 19510
data_port = 19511
duration = 12
evict_after = 10
peer = 127.0.0.1:19512
EOF

cat << 'EOF' > /tmp/test_mb_b2.conf
bind = 127.0.0.1
control_port = 19512
data_port = 19513
duration = 12
evict_after = 10
peer = 127.0.0.1:19510
peer = 127.0.0.1:19514
EOF

cat << 'EOF' > /tmp/test_mb_b3.conf
bind = 127.0.0.1
control_port = 19514
data_port = 19515
duration = 12
evict_after = 10
peer = 127.0.0.1:19512
EOF

cat << 'EOF' > /tmp/test_mb_sub3.conf
broker_control = 127.0.0.1:19514
log = /tmp/test_mb_sub3.log
duration = 9
subscribe = north/station7/temperature qos=2
EOF

cat << 'EOF' > /tmp/test_mb_pub1.conf
broker_control = 127.0.0.1:19510
log = /tmp/test_mb_pub1.log
start_after = 2
drain = 3
publish = north/station7/temperature qos=2 count=8 rate=4
publish = south/station1/humidity qos=2 count=4 rate=4
EOF

rm -f /tmp/test_mb_*.log

./run.sh broker --id mb_b1 --config /tmp/test_mb_b1.conf >/dev/null 2>&1 &
PID_MB_B1=$!
./run.sh broker --id mb_b2 --config /tmp/test_mb_b2.conf >/dev/null 2>&1 &
PID_MB_B2=$!
./run.sh broker --id mb_b3 --config /tmp/test_mb_b3.conf >/dev/null 2>&1 &
PID_MB_B3=$!
./run.sh subscriber --id mb_s3 --config /tmp/test_mb_sub3.conf >/dev/null 2>&1 &
PID_MB_S3=$!
./run.sh publisher --id mb_p1 --config /tmp/test_mb_pub1.conf >/dev/null 2>&1 &
PID_MB_P1=$!

wait $PID_MB_P1 2>/dev/null
sleep 1
kill $PID_MB_B1 $PID_MB_B2 $PID_MB_B3 $PID_MB_S3 2>/dev/null
wait $PID_MB_B1 $PID_MB_B2 $PID_MB_B3 $PID_MB_S3 2>/dev/null

MB_PUB_COUNT=$(wc -l < /tmp/test_mb_pub1.log 2>/dev/null || echo 0)
MB_SUB_COUNT=$(wc -l < /tmp/test_mb_sub3.log 2>/dev/null || echo 0)
MB_SUB_UNWANTED=$(grep -c "south/station1/humidity" /tmp/test_mb_sub3.log 2>/dev/null || true)
MB_SUB_UNWANTED=${MB_SUB_UNWANTED:-0}
assert_equal "$MB_PUB_COUNT" 12 "Multi-broker: publicador em b1 emitiu 12 mensagens"
assert_equal "$MB_SUB_COUNT" 8 "Multi-broker: subscritor em b3 recebeu as 8 mensagens a 2 saltos"
assert_equal "$MB_SUB_UNWANTED" 0 "Multi-broker: tópico não subscrito não chegou a b3"

# ---------------------------------------------------------
# 14. TESTE MULTI-BROKER COM AÇÕES DINÂMICAS 'at' A 2 SALTOS
# ---------------------------------------------------------
log_info "14. Testar ações dinâmicas 'at' a 2 brokers de distância (b1 — b2 — b3)..."

cat << 'EOF' > /tmp/test_mbat_b1.conf
bind = 127.0.0.1
control_port = 19530
data_port = 19531
duration = 14
evict_after = 10
peer = 127.0.0.1:19532
EOF

cat << 'EOF' > /tmp/test_mbat_b2.conf
bind = 127.0.0.1
control_port = 19532
data_port = 19533
duration = 14
evict_after = 10
peer = 127.0.0.1:19530
peer = 127.0.0.1:19534
EOF

cat << 'EOF' > /tmp/test_mbat_b3.conf
bind = 127.0.0.1
control_port = 19534
data_port = 19535
duration = 14
evict_after = 10
peer = 127.0.0.1:19532
EOF

cat << 'EOF' > /tmp/test_mbat_sub3.conf
broker_control = 127.0.0.1:19534
log = /tmp/test_mbat_sub3.log
duration = 10
subscribe = north/station7/humidity qos=2
at = 4 unsubscribe=north/station7/humidity
at = 5 subscribe=north/station7/temperature qos=2
EOF

cat << 'EOF' > /tmp/test_mbat_pub1.conf
broker_control = 127.0.0.1:19530
log = /tmp/test_mbat_pub1.log
start_after = 2
drain = 2
publish = north/station7/humidity qos=2 count=6 rate=1
publish = north/station7/temperature qos=2 count=6 rate=1
EOF

rm -f /tmp/test_mbat_*.log

./run.sh broker --id mbat_b1 --config /tmp/test_mbat_b1.conf >/dev/null 2>&1 &
PID_MBAT_B1=$!
./run.sh broker --id mbat_b2 --config /tmp/test_mbat_b2.conf >/dev/null 2>&1 &
PID_MBAT_B2=$!
./run.sh broker --id mbat_b3 --config /tmp/test_mbat_b3.conf >/dev/null 2>&1 &
PID_MBAT_B3=$!
./run.sh subscriber --id mbat_s3 --config /tmp/test_mbat_sub3.conf >/dev/null 2>&1 &
PID_MBAT_S3=$!
./run.sh publisher --id mbat_p1 --config /tmp/test_mbat_pub1.conf >/dev/null 2>&1 &
PID_MBAT_P1=$!

wait $PID_MBAT_P1 2>/dev/null
wait $PID_MBAT_S3 2>/dev/null
kill $PID_MBAT_B1 $PID_MBAT_B2 $PID_MBAT_B3 2>/dev/null
wait $PID_MBAT_B1 $PID_MBAT_B2 $PID_MBAT_B3 2>/dev/null

MBAT_HUM=$(grep -c "north/station7/humidity" /tmp/test_mbat_sub3.log 2>/dev/null || true)
MBAT_TEMP=$(grep -c "north/station7/temperature" /tmp/test_mbat_sub3.log 2>/dev/null || true)
MBAT_HUM=${MBAT_HUM:-0}
MBAT_TEMP=${MBAT_TEMP:-0}
if [ "$MBAT_HUM" -ge 1 ] && [ "$MBAT_HUM" -le 4 ]; then
    echo -e "${GREEN}[PASS]${NC} Multi-broker: at unsubscribe em b3 interrompeu humidity (Recebidas: $MBAT_HUM/6)"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} Multi-broker: at unsubscribe em b3 não interrompeu humidity (Recebidas: $MBAT_HUM/6)"
    FAILED=$((FAILED + 1))
fi
if [ "$MBAT_TEMP" -ge 1 ] && [ "$MBAT_TEMP" -le 4 ]; then
    echo -e "${GREEN}[PASS]${NC} Multi-broker: at subscribe em b3 ativou temperature a 2 saltos (Recebidas: $MBAT_TEMP/6)"
    PASSED=$((PASSED + 1))
else
    echo -e "${RED}[FAIL]${NC} Multi-broker: at subscribe em b3 não ativou temperature a 2 saltos (Recebidas: $MBAT_TEMP/6)"
    FAILED=$((FAILED + 1))
fi

# ---------------------------------------------------------
# RESUMO FINAL
# ---------------------------------------------------------
echo "---------------------------------------------------------"
echo -e "Testes Concluídos: ${GREEN}$PASSED Passaram${NC} | ${RED}$FAILED Falharam${NC}"
echo "---------------------------------------------------------"

if [ "$FAILED" -eq 0 ]; then
    exit 0
else
    exit 1
fi