#!/usr/bin/env bash
# Measure the resident memory (RSS) of the Sluice gateway: idle, and under a
# small load, against the local fake upstream. Never calls a real LLM API.
#
#   ./run-sluice.sh            # idle, load and stream, REPS times each
#   ./run-sluice.sh idle       # one scenario: idle | load | stream
#
# Do not run it at the same time as run-litellm.sh: they share the fake's port.
set -euo pipefail

BENCH_DIR="${BENCH_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
SLUICE_BIN="${SLUICE_BIN:-$BENCH_DIR/sluice}"             # the gateway under test
MKSESSION_BIN="${MKSESSION_BIN:-$BENCH_DIR/mksession}"    # go build -o mksession ./test/e2e/mksession
FAKEUPSTREAM="${FAKEUPSTREAM:-$BENCH_DIR/fakeupstream}"   # go build -o fakeupstream ./cmd/fakeupstream
LOADGEN="${LOADGEN:-$BENCH_DIR/loadgen/loadgen}"          # (cd loadgen && go build -o loadgen .)
RAW_DIR="${RAW_DIR:-$BENCH_DIR/raw/sluice}"
FAKE_PORT="${FAKE_PORT:-18790}"
PORT="${PORT:-18701}"
REPS="${REPS:-3}"                  # fresh processes per scenario
REQUESTS="${REQUESTS:-2000}"
CONCURRENCY="${CONCURRENCY:-20}"
IDLE_WAIT_S="${IDLE_WAIT_S:-30}"   # wait after ready before the idle samples
SETTLE_S="${SETTLE_S:-5}"          # wait after ready before the load
AFTER_LOAD_S="${AFTER_LOAD_S:-30}" # keep sampling this long after the load

TARGET=sluice
HEALTH_PATH=/health
ADMIN_EMAIL=bench-admin@example.com
ENC_KEY=""
API_KEY=""

for f in "$SLUICE_BIN" "$MKSESSION_BIN" "$FAKEUPSTREAM" "$LOADGEN"; do
  [ -x "$f" ] || { echo "missing executable: $f" >&2; exit 1; }
done

# shellcheck source=lib.sh
. "$BENCH_DIR/lib.sh"

# A clean environment: only the fake Anthropic account, so every request goes
# to the Anthropic Messages API on the fake. The store is a new SQLite file.
target_command() { # $1 = run dir
  ENC_KEY=$(head -c 32 /dev/urandom | base64)
  mkdir -p "$1/data"
  SERVER_CMD=(env -i "PATH=$PATH"
    "SLUICE_PORT=$PORT"
    "SLUICE_DATA_DIR=$1/data"
    "SLUICE_PROVIDER_ENCRYPTION_KEY=$ENC_KEY"
    "SLUICE_ANTHROPIC_API_KEYS=sk-ant-fake"
    "SLUICE_ANTHROPIC_BASE_URL=http://127.0.0.1:$FAKE_PORT"
    "SLUICE_BILLING_ANTHROPIC_ORIGIN=http://127.0.0.1:$FAKE_PORT"
    "SLUICE_BILLING_OPENAI_ORIGIN=http://127.0.0.1:$FAKE_PORT"
    "$SLUICE_BIN" serve)
}

admin_api() { # $1 = method, $2 = path, $3 = JSON body (optional)
  curl -sS --fail-with-body -X "$1" "http://127.0.0.1:$PORT/admin/api/$2" \
    -H "cookie: sluice_admin=$SESSION_TOKEN" -H "x-csrf-token: $SESSION_CSRF" \
    -H 'content-type: application/json' ${3:+-d "$3"}
}
json_field() { sed -E "s/.*\"$1\":\"([^\"]+)\".*/\1/"; } # first-level string field from stdin

# Mint a portal session the way the e2e harness does, then create an app and
# an API key through the admin API. Budgets and a rate limit are set on both
# so those checks run on every request.
target_after_ready() { # $1 = run dir
  local session app key
  session=$(env -i "PATH=$PATH" "SLUICE_PROVIDER_ENCRYPTION_KEY=$ENC_KEY" \
    "$MKSESSION_BIN" -data "$1/data" -email "$ADMIN_EMAIL")
  SESSION_TOKEN=$(echo "$session" | json_field token)
  SESSION_CSRF=$(echo "$session" | json_field csrf)
  app=$(admin_api POST apps '{"name":"bench","default_model":"fast","monthly_budget_usd":1000,"rpm_limit":1000000}')
  key=$(admin_api POST keys "{\"app_id\":\"$(echo "$app" | sed -E 's/.*"id":"(app_[^"]+)".*/\1/')\",\"name\":\"service\",\"monthly_budget_usd\":100,\"rpm_limit\":1000000}")
  API_KEY=$(echo "$key" | json_field secret)
  case "$API_KEY" in gw_*) ;; *) die "could not create a Sluice API key: $key" ;; esac
}

# Proof that usage recording was on: the gateway's own usage report must
# count every request of the load.
target_after_load() { # $1 = run dir
  local usage
  usage=$(admin_api GET usage)
  {
    echo "sluice_usage_requests=$(echo "$usage" | sed -E 's/.*"summary":\{"requests":([0-9]+).*/\1/')"
    echo "sluice_usage_cost_micros=$(echo "$usage" | sed -E 's/.*"summary":\{[^}]*"cost_micros":([0-9]+).*/\1/')"
    echo "sluice_db_bytes=$(stat -f %z "$1/data/sluice.sqlite" 2>/dev/null || echo NA)"
  } >>"$1/result.env"
}

run_scenarios "${1:-all}"
