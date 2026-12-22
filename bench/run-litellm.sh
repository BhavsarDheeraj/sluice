#!/usr/bin/env bash
# Measure the resident memory (RSS) of the LiteLLM proxy: idle, and under a
# small load, against the local fake upstream. Never calls a real LLM API.
#
#   ./run-litellm.sh            # idle, load and stream, REPS times each
#   ./run-litellm.sh idle       # one scenario: idle | load | stream
#
# Set up the virtualenv once (any Python that LiteLLM has wheels for):
#   python3.12 -m venv venv-litellm && venv-litellm/bin/pip install 'litellm[proxy]'
#
# Do not run it at the same time as run-sluice.sh: they share the fake's port.
set -euo pipefail

BENCH_DIR="${BENCH_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
LITELLM_VENV="${LITELLM_VENV:-$BENCH_DIR/venv-litellm}"   # virtualenv with litellm[proxy]
LITELLM_CONFIG="${LITELLM_CONFIG:-$BENCH_DIR/config.yaml}"
LITELLM_MASTER_KEY="${LITELLM_MASTER_KEY:-sk-bench-master-fake}" # must match config.yaml
FAKEUPSTREAM="${FAKEUPSTREAM:-$BENCH_DIR/fakeupstream}"   # go build -o fakeupstream ./cmd/fakeupstream
LOADGEN="${LOADGEN:-$BENCH_DIR/loadgen/loadgen}"          # (cd loadgen && go build -o loadgen .)
RAW_DIR="${RAW_DIR:-$BENCH_DIR/raw/litellm}"
FAKE_PORT="${FAKE_PORT:-18790}"    # must match api_base in config.yaml
PORT="${PORT:-18702}"
REPS="${REPS:-3}"                  # fresh processes per scenario
REQUESTS="${REQUESTS:-2000}"
CONCURRENCY="${CONCURRENCY:-20}"
IDLE_WAIT_S="${IDLE_WAIT_S:-30}"   # wait after ready before the idle samples
SETTLE_S="${SETTLE_S:-5}"          # wait after ready before the load
AFTER_LOAD_S="${AFTER_LOAD_S:-30}" # keep sampling this long after the load

TARGET=litellm
HEALTH_PATH=/health/liveliness
API_KEY=""

for f in "$LITELLM_VENV/bin/litellm" "$FAKEUPSTREAM" "$LOADGEN"; do
  [ -x "$f" ] || { echo "missing executable: $f" >&2; exit 1; }
done
grep -q "127.0.0.1:$FAKE_PORT" "$LITELLM_CONFIG" \
  || { echo "api_base in $LITELLM_CONFIG does not point at 127.0.0.1:$FAKE_PORT" >&2; exit 1; }
grep -q "master_key: $LITELLM_MASTER_KEY" "$LITELLM_CONFIG" \
  || { echo "master_key in $LITELLM_CONFIG is not $LITELLM_MASTER_KEY" >&2; exit 1; }

# shellcheck source=lib.sh
. "$BENCH_DIR/lib.sh"

# A clean environment with an empty HOME: no database, no Redis, no provider
# keys from the shell. One worker, which is also LiteLLM's default.
# LITELLM_LOCAL_MODEL_COST_MAP=True makes LiteLLM read the price list bundled
# in the package instead of downloading it at startup.
target_command() { # $1 = run dir
  mkdir -p "$1/home"
  SERVER_CMD=(env -i "PATH=$PATH" "HOME=$1/home"
    "LITELLM_LOCAL_MODEL_COST_MAP=True"
    "$LITELLM_VENV/bin/litellm" --config "$LITELLM_CONFIG"
    --host 127.0.0.1 --port "$PORT" --num_workers 1)
}

# Nothing to provision without a database: clients use the master key.
target_after_ready() { API_KEY="$LITELLM_MASTER_KEY"; }

target_after_load() { :; }

run_scenarios "${1:-all}"
