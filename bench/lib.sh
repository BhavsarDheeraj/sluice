# Shared functions for run-sluice.sh and run-litellm.sh. Source it, do not run it.
# Works with the bash 3.2 that ships with macOS.
#
# The caller sets: TARGET, RAW_DIR, LOADGEN, FAKEUPSTREAM, FAKE_PORT, PORT,
# HEALTH_PATH, REPS, REQUESTS, CONCURRENCY, IDLE_WAIT_S, SETTLE_S, AFTER_LOAD_S
# and defines three hooks:
#   target_command <run dir>     fills the SERVER_CMD array (an external command)
#   target_after_ready <run dir> provisions the server and sets API_KEY
#   target_after_load <run dir>  appends target-specific checks to result.env

FAKE_PID=""
TIME_PID=""
SERVER_PID=""
SAMPLER_PID=""

log() { printf '[%s] %s\n' "$(date +%H:%M:%S)" "$*" >&2; }
die() { log "ERROR: $*"; exit 1; }
now_ms() { echo $(( $("$LOADGEN" now) / 1000000 )); }

port_must_be_free() {
  if lsof -nP -iTCP:"$1" -sTCP:LISTEN >/dev/null 2>&1; then
    die "port $1 is already in use; stop that process first"
  fi
}

start_fake() { # $1 = run dir
  port_must_be_free "$FAKE_PORT"
  "$FAKEUPSTREAM" -port "$FAKE_PORT" -lenient >"$1/fake.log" 2>&1 &
  FAKE_PID=$!
  "$LOADGEN" waitready -url "http://127.0.0.1:$FAKE_PORT/v1/models" -timeout 10s >/dev/null
}

# start_server launches SERVER_CMD under /usr/bin/time -l, which prints the
# kernel's lifetime peak RSS and peak memory footprint when the server exits.
# Sets SERVER_PID and COLD_MS (spawn to the first 200 from the health URL).
start_server() { # $1 = run dir
  port_must_be_free "$PORT"
  local t0
  t0=$("$LOADGEN" now)
  /usr/bin/time -l -o "$1/time.txt" "${SERVER_CMD[@]}" >"$1/server.log" 2>&1 &
  TIME_PID=$!
  COLD_MS=$("$LOADGEN" waitready -url "http://127.0.0.1:$PORT$HEALTH_PATH" -t0 "$t0" -timeout 180s) \
    || { tail -n 30 "$1/server.log" >&2; die "$TARGET never became ready"; }
  SERVER_PID=$(pgrep -P "$TIME_PID" | head -n 1 || true)
  [ -n "$SERVER_PID" ] || die "could not find the $TARGET process under time (pid $TIME_PID)"
}

kill_tree() { # $1 = pid, $2 = signal
  local kid
  for kid in $(pgrep -P "$1" 2>/dev/null || true); do kill_tree "$kid" "$2"; done
  kill "-$2" "$1" 2>/dev/null || true
}

stop_server() {
  if [ -n "$SERVER_PID" ]; then
    kill -TERM "$SERVER_PID" 2>/dev/null || true
    local i=0
    while kill -0 "$SERVER_PID" 2>/dev/null && [ "$i" -lt 150 ]; do sleep 0.1; i=$((i + 1)); done
    kill_tree "$SERVER_PID" KILL
  fi
  if [ -n "$TIME_PID" ]; then wait "$TIME_PID" 2>/dev/null || true; fi
  SERVER_PID=""
  TIME_PID=""
}

stop_fake() {
  if [ -n "$FAKE_PID" ]; then
    kill -TERM "$FAKE_PID" 2>/dev/null || true
    wait "$FAKE_PID" 2>/dev/null || true
  fi
  FAKE_PID=""
}

stop_sampler() {
  if [ -n "$SAMPLER_PID" ]; then
    kill -TERM "$SAMPLER_PID" 2>/dev/null || true
    wait "$SAMPLER_PID" 2>/dev/null || true
  fi
  SAMPLER_PID=""
}

cleanup() {
  stop_sampler
  stop_server
  stop_fake
}
trap cleanup EXIT
trap 'exit 130' INT TERM

# ---------- statistics over samples.csv ----------
# Columns: 1 unix_ms, 2 main_rss_kb, 3 tree_rss_kb, 4 nprocs,
#          5 main_footprint_kb, 6 tree_footprint_kb (NA where not available)

median_col() { # $1 = csv, $2 = column number
  awk -F, -v c="$2" 'NR > 1 && $c != "NA" { print $c }' "$1" | sort -n | awk '
    { a[NR] = $1 }
    END {
      if (NR == 0) print "NA"
      else if (NR % 2) print a[(NR + 1) / 2]
      else printf "%.0f\n", (a[NR / 2] + a[NR / 2 + 1]) / 2
    }'
}
max_col_from() { # $1 = csv, $2 = column, $3 = first unix_ms to include
  awk -F, -v c="$2" -v from="$3" '
    NR > 1 && $1 >= from && $c != "NA" { if (!seen || $c + 0 > m) m = $c + 0; seen = 1 }
    END { print (seen ? m : "NA") }' "$1"
}
min_col() { # $1 = csv, $2 = column
  awk -F, -v c="$2" '
    NR > 1 && $c != "NA" { if (!seen || $c + 0 < m) m = $c + 0; seen = 1 }
    END { print (seen ? m : "NA") }' "$1"
}
# host_snapshot records how short of memory the whole machine is: under memory
# pressure macOS compresses or swaps out idle pages, which lowers a process's
# RSS without the process freeing anything.
host_snapshot() { # $1 = run dir
  {
    echo "swap: $(sysctl -n vm.swapusage)"
    memory_pressure 2>/dev/null | grep -E 'free percentage' || true
    vm_stat | grep -E 'Pages free|Pages stored in compressor|Pages occupied by compressor'
  } >"$1/host-memory.txt" 2>/dev/null || true
}
last_before() { # $1 = csv, $2 = column, $3 = unix_ms: the last sample taken before it
  awk -F, -v c="$2" -v t="$3" 'NR > 1 && $1 < t { v = $c } END { print (v == "" ? "NA" : v) }' "$1"
}
first_at_or_after() { # $1 = csv, $2 = column, $3 = unix_ms
  awk -F, -v c="$2" -v t="$3" 'NR > 1 && $1 >= t { print $c; found = 1; exit } END { if (!found) print "NA" }' "$1"
}
time_field() { # $1 = time.txt, $2 = label printed by /usr/bin/time -l
  awk -v label="$2" 'index($0, label) { print $1; found = 1 } END { if (!found) print "NA" }' "$1"
}

finish_run() { # $1 = run dir: stop everything, then record what the kernel saw
  stop_server
  stop_fake
  {
    echo "kernel_max_rss_bytes=$(time_field "$1/time.txt" "maximum resident set size")"
    echo "kernel_peak_footprint_bytes=$(time_field "$1/time.txt" "peak memory footprint")"
  } >>"$1/result.env"
  # Keep the start and the end of the server log; the full log is one line per request.
  { head -n 60 "$1/server.log"; echo "[...]"; tail -n 15 "$1/server.log"; } >"$1/server.log.excerpt" 2>/dev/null || true
  rm -f "$1/server.log"
  rm -rf "$1/data" "$1/home" # the throwaway SQLite store / LiteLLM home
}

# ---------- scenarios ----------

# Idle: ready, wait IDLE_WAIT_S, then 10 samples one second apart; report the median.
run_idle() { # $1 = repetition
  local dir="$RAW_DIR/idle-$1"
  rm -rf "$dir"; mkdir -p "$dir"
  log "$TARGET idle run $1"
  host_snapshot "$dir"
  start_fake "$dir"
  target_command "$dir"
  start_server "$dir"
  target_after_ready "$dir"
  sleep "$IDLE_WAIT_S"
  "$LOADGEN" sample -pid "$SERVER_PID" -interval 1s -count 10 -out "$dir/samples.csv"
  {
    echo "target=$TARGET"
    echo "scenario=idle"
    echo "rep=$1"
    echo "cold_start_ms=$COLD_MS"
    echo "idle_main_rss_kb=$(median_col "$dir/samples.csv" 2)"
    echo "idle_tree_rss_kb=$(median_col "$dir/samples.csv" 3)"
    echo "idle_tree_rss_min_kb=$(min_col "$dir/samples.csv" 3)"
    echo "idle_tree_rss_max_kb=$(max_col_from "$dir/samples.csv" 3 0)"
    echo "idle_main_footprint_kb=$(median_col "$dir/samples.csv" 5)"
    echo "idle_tree_footprint_kb=$(median_col "$dir/samples.csv" 6)"
    echo "max_procs=$(max_col_from "$dir/samples.csv" 4 0)"
    echo "upstream_requests=$("$LOADGEN" count -url "http://127.0.0.1:$FAKE_PORT")"
  } >"$dir/result.env"
  finish_run "$dir"
  log "  $(tr '\n' ' ' <"$dir/result.env")"
}

# Load: ready, settle, then REQUESTS requests at CONCURRENCY while RSS is
# sampled every 0.5 s, and for AFTER_LOAD_S seconds after the last reply.
run_load() { # $1 = scenario name (load or stream), $2 = repetition
  local dir="$RAW_DIR/$1-$2" stream_flag="" start_ms end_ms
  [ "$1" = stream ] && stream_flag="-stream"
  rm -rf "$dir"; mkdir -p "$dir"
  log "$TARGET $1 run $2"
  host_snapshot "$dir"
  start_fake "$dir"
  target_command "$dir"
  start_server "$dir"
  target_after_ready "$dir"
  sleep "$SETTLE_S"
  "$LOADGEN" sample -pid "$SERVER_PID" -interval 500ms -out "$dir/samples.csv" &
  SAMPLER_PID=$!
  sleep 2
  start_ms=$(now_ms)
  # shellcheck disable=SC2086
  "$LOADGEN" load -url "http://127.0.0.1:$PORT/v1/chat/completions" -key "$API_KEY" -model fast \
    -n "$REQUESTS" -c "$CONCURRENCY" $stream_flag >"$dir/loadgen.txt"
  end_ms=$(now_ms)
  sleep "$AFTER_LOAD_S"
  sleep 1.5
  stop_sampler
  {
    echo "target=$TARGET"
    echo "scenario=$1"
    echo "rep=$2"
    echo "cold_start_ms=$COLD_MS"
    echo "load_start_ms=$start_ms"
    echo "load_end_ms=$end_ms"
    echo "preload_main_rss_kb=$(last_before "$dir/samples.csv" 2 "$start_ms")"
    echo "preload_tree_rss_kb=$(last_before "$dir/samples.csv" 3 "$start_ms")"
    echo "peak_main_rss_kb=$(max_col_from "$dir/samples.csv" 2 "$start_ms")"
    echo "peak_tree_rss_kb=$(max_col_from "$dir/samples.csv" 3 "$start_ms")"
    echo "after_main_rss_kb=$(first_at_or_after "$dir/samples.csv" 2 $((end_ms + AFTER_LOAD_S * 1000)))"
    echo "after_tree_rss_kb=$(first_at_or_after "$dir/samples.csv" 3 $((end_ms + AFTER_LOAD_S * 1000)))"
    echo "preload_tree_footprint_kb=$(last_before "$dir/samples.csv" 6 "$start_ms")"
    echo "peak_tree_footprint_kb=$(max_col_from "$dir/samples.csv" 6 "$start_ms")"
    echo "after_tree_footprint_kb=$(first_at_or_after "$dir/samples.csv" 6 $((end_ms + AFTER_LOAD_S * 1000)))"
    echo "max_procs=$(max_col_from "$dir/samples.csv" 4 0)"
    grep -E '^(requests|ok|errors|duration_s|rps|p50_ms|p95_ms|p99_ms|max_ms|status_[A-Za-z0-9_]+|first_error)=' "$dir/loadgen.txt"
    echo "upstream_requests=$("$LOADGEN" count -url "http://127.0.0.1:$FAKE_PORT")"
  } >"$dir/result.env"
  target_after_load "$dir"
  finish_run "$dir"
  log "  $(grep -E '^(cold_start_ms|preload_tree_rss_kb|peak_tree_rss_kb|after_tree_rss_kb|peak_tree_footprint_kb|after_tree_footprint_kb|rps|errors|upstream_requests|kernel_max_rss_bytes)=' "$dir/result.env" | tr '\n' ' ')"
}

run_scenarios() { # $1 = idle | load | stream | all
  local which="${1:-all}" rep
  mkdir -p "$RAW_DIR"
  case "$which" in idle|load|stream|all) ;; *) die "usage: $0 [idle|load|stream|all]" ;; esac
  for rep in $(seq 1 "$REPS"); do
    if [ "$which" = idle ] || [ "$which" = all ]; then run_idle "$rep"; fi
  done
  for rep in $(seq 1 "$REPS"); do
    if [ "$which" = load ] || [ "$which" = all ]; then run_load load "$rep"; fi
  done
  for rep in $(seq 1 "$REPS"); do
    if [ "$which" = stream ] || [ "$which" = all ]; then run_load stream "$rep"; fi
  done
  log "$TARGET done; raw logs in $RAW_DIR"
}
