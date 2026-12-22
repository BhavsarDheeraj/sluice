#!/usr/bin/env bash
# Turn the raw logs of run-sluice.sh and run-litellm.sh into:
#   environment.txt          machine, versions and on-disk sizes
#   litellm-venv-freeze.txt  exact package versions in the LiteLLM virtualenv
#   summary.md               the results tables: median (min–max) over the runs
# Run it after both run scripts have finished, not while they are measuring.
set -euo pipefail

BENCH_DIR="${BENCH_DIR:-$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)}"
SLUICE_BIN="${SLUICE_BIN:-$BENCH_DIR/sluice}"
LITELLM_VENV="${LITELLM_VENV:-$BENCH_DIR/venv-litellm}"
RAW="${RAW:-$BENCH_DIR/raw}"                               # main runs: 3 per scenario
RAW_SUSTAINED="${RAW_SUSTAINED:-$BENCH_DIR/raw-sustained}" # optional longer run, 1 per target
RAW_EARLIER="${RAW_EARLIER:-$BENCH_DIR/raw-pass1}"         # optional earlier pass (RSS only)

# ---------- environment ----------
{
  echo "date: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
  echo "cpu: $(sysctl -n machdep.cpu.brand_string)"
  echo "cores: $(sysctl -n hw.ncpu)"
  echo "memory_bytes: $(sysctl -n hw.memsize)"
  echo "os: $(sw_vers -productName) $(sw_vers -productVersion) ($(sw_vers -buildVersion)), $(uname -m)"
  echo "go: $(go version 2>/dev/null || echo 'not installed')"
  echo "sluice_version: $("$SLUICE_BIN" version 2>/dev/null | head -n 1 || echo unknown)"
  echo "sluice_binary_bytes: $(stat -f %z "$SLUICE_BIN")"
  echo "sluice_binary_sha256: $(shasum -a 256 "$SLUICE_BIN" | cut -d' ' -f1)"
  echo "sluice_build_info:"
  go version -m "$SLUICE_BIN" 2>/dev/null | grep -E 'go1|vcs\.|CGO_ENABLED|GOARCH|GOOS|-ldflags' | sed 's/^/  /' || true
  echo "python: $("$LITELLM_VENV/bin/python" --version 2>&1) ($("$LITELLM_VENV/bin/python" -c 'import sys; print(sys.base_prefix)'))"
  echo "litellm: $("$LITELLM_VENV/bin/pip" show litellm 2>/dev/null | awk '/^Version:/ { print $2 }')"
  echo "litellm_venv_du_sh: $(du -sh "$LITELLM_VENV" | cut -f1)"
  echo "litellm_venv_kib: $(du -sk "$LITELLM_VENV" | cut -f1)"
  echo "litellm_venv_packages: $("$LITELLM_VENV/bin/pip" freeze 2>/dev/null | wc -l | tr -d ' ')"
  echo "host_swap_now: $(sysctl -n vm.swapusage)"
} >"$BENCH_DIR/environment.txt"
"$LITELLM_VENV/bin/pip" freeze >"$BENCH_DIR/litellm-venv-freeze.txt" 2>/dev/null

# ---------- tables ----------
values() { # $1 = raw dir, $2 = target, $3 = scenario (or '*'), $4 = key
  local f
  for f in "$1/$2"/$3-*/result.env; do
    [ -f "$f" ] || continue
    awk -F= -v k="$4" '$1 == k && $2 != "NA" { print $2 }' "$f"
  done
}
stats() { # stdin = numbers; $1 = divisor, $2 = printf format; prints "median (min–max)"
  sort -n | awk -v d="$1" -v fmt="$2" '
    { a[NR] = $1 }
    END {
      if (NR == 0) { printf "n/a"; exit }
      med = (NR % 2) ? a[(NR + 1) / 2] : (a[NR / 2] + a[NR / 2 + 1]) / 2
      if (NR == 1) printf fmt, med / d
      else printf fmt " (" fmt "–" fmt ")", med / d, a[1] / d, a[NR] / d
    }'
}
total() { awk '{ s += $1 } END { printf "%d", s }'; }
row() { # $1 = raw dir, $2 = label, $3 = scenario, $4 = key, $5 = divisor, $6 = format
  printf '| %s | %s | %s |\n' "$2" \
    "$(values "$1" sluice "$3" "$4" | stats "$5" "$6")" \
    "$(values "$1" litellm "$3" "$4" | stats "$5" "$6")"
}
errors_row() { # $1 = raw dir, $2 = scenario
  printf '| Errors / requests, all runs | %s / %s | %s / %s |\n' \
    "$(values "$1" sluice "$2" errors | total)" "$(values "$1" sluice "$2" requests | total)" \
    "$(values "$1" litellm "$2" errors | total)" "$(values "$1" litellm "$2" requests | total)"
}
upstream_row() { # $1 = raw dir, $2 = scenario
  printf '| Requests seen by the fake upstream, all runs | %s | %s |\n' \
    "$(values "$1" sluice "$2" upstream_requests | total)" "$(values "$1" litellm "$2" upstream_requests | total)"
}
header() { echo "| Metric | Sluice | LiteLLM |"; echo "|---|---|---|"; }
idle_table() { # $1 = raw dir
  header
  row "$1" "Idle RSS (\`ps\`), main process, MiB" idle idle_main_rss_kb 1024 "%.1f"
  row "$1" "Idle RSS (\`ps\`), process tree, MiB" idle idle_tree_rss_kb 1024 "%.1f"
  row "$1" "Idle memory footprint, process tree, MiB" idle idle_tree_footprint_kb 1024 "%.1f"
  row "$1" "Processes in the tree" idle max_procs 1 "%d"
  row "$1" "Lifetime peak RSS reported by the kernel, MiB" idle kernel_max_rss_bytes 1048576 "%.1f"
  row "$1" "Lifetime peak memory footprint reported by the kernel, MiB" idle kernel_peak_footprint_bytes 1048576 "%.1f"
}
load_table() { # $1 = raw dir, $2 = scenario
  header
  row "$1" "RSS just before the load, MiB" "$2" preload_tree_rss_kb 1024 "%.1f"
  row "$1" "Peak RSS, 0.5 s samples, main process, MiB" "$2" peak_main_rss_kb 1024 "%.1f"
  row "$1" "Peak RSS, 0.5 s samples, process tree, MiB" "$2" peak_tree_rss_kb 1024 "%.1f"
  row "$1" "RSS 30 s after the load ended, process tree, MiB" "$2" after_tree_rss_kb 1024 "%.1f"
  row "$1" "Lifetime peak RSS reported by the kernel, MiB" "$2" kernel_max_rss_bytes 1048576 "%.1f"
  row "$1" "Memory footprint just before the load, MiB" "$2" preload_tree_footprint_kb 1024 "%.1f"
  row "$1" "Peak memory footprint, 0.5 s samples, MiB" "$2" peak_tree_footprint_kb 1024 "%.1f"
  row "$1" "Memory footprint 30 s after the load ended, MiB" "$2" after_tree_footprint_kb 1024 "%.1f"
  row "$1" "Lifetime peak memory footprint reported by the kernel, MiB" "$2" kernel_peak_footprint_bytes 1048576 "%.1f"
  row "$1" "Processes in the tree" "$2" max_procs 1 "%d"
  row "$1" "Requests per second" "$2" rps 1 "%.0f"
  row "$1" "Load duration, s" "$2" duration_s 1 "%.2f"
  row "$1" "Latency p50, ms" "$2" p50_ms 1 "%.1f"
  row "$1" "Latency p99, ms" "$2" p99_ms 1 "%.1f"
  errors_row "$1" "$2"
  upstream_row "$1" "$2"
}

{
  echo "Each cell is the median over the runs, with (min–max). MiB = 1,048,576 bytes."
  echo
  echo "### Idle (30 s after ready, median of 10 samples 1 s apart; 3 fresh processes)"
  echo
  idle_table "$RAW"
  echo
  echo "### Non-streaming load (2,000 requests, concurrency 20; 3 fresh processes)"
  echo
  load_table "$RAW" load
  echo
  echo "### Streaming load (2,000 requests with \`stream: true\`, concurrency 20; 3 fresh processes)"
  echo
  load_table "$RAW" stream
  echo
  echo "### Start-up and size on disk"
  echo
  header
  row "$RAW" "Start to first 200 from the health URL, ms (all 9 starts, warm file cache)" '*' cold_start_ms 1 "%.0f"
  printf '| Size on disk | %s (one binary, %s bytes) | %s (virtualenv, %s packages) |\n' \
    "$(awk '/^sluice_binary_bytes:/ { printf "%.1f MiB", $2 / 1048576 }' "$BENCH_DIR/environment.txt")" \
    "$(awk '/^sluice_binary_bytes:/ { print $2 }' "$BENCH_DIR/environment.txt")" \
    "$(awk '/^litellm_venv_kib:/ { printf "%.0f MiB", $2 / 1024 }' "$BENCH_DIR/environment.txt")" \
    "$(awk '/^litellm_venv_packages:/ { print $2 }' "$BENCH_DIR/environment.txt")"
  if [ -d "$RAW_SUSTAINED/sluice" ] && [ -d "$RAW_SUSTAINED/litellm" ]; then
    echo
    echo "### Supplementary: longer non-streaming load (20,000 requests, concurrency 20; 1 run each)"
    echo
    load_table "$RAW_SUSTAINED" load
  fi
  if [ -d "$RAW_EARLIER/sluice" ] && [ -d "$RAW_EARLIER/litellm" ]; then
    echo
    echo "### Earlier pass of the same scripts, before the footprint columns were added (RSS only; 3 fresh processes per scenario)"
    echo
    header
    row "$RAW_EARLIER" "Idle RSS, process tree, MiB" idle idle_tree_rss_kb 1024 "%.1f"
    row "$RAW_EARLIER" "Non-streaming: RSS just before the load, MiB" load preload_tree_rss_kb 1024 "%.1f"
    row "$RAW_EARLIER" "Non-streaming: peak RSS, MiB" load peak_tree_rss_kb 1024 "%.1f"
    row "$RAW_EARLIER" "Non-streaming: RSS 30 s after, MiB" load after_tree_rss_kb 1024 "%.1f"
    row "$RAW_EARLIER" "Non-streaming: lifetime peak RSS (kernel), MiB" load kernel_max_rss_bytes 1048576 "%.1f"
    row "$RAW_EARLIER" "Non-streaming: requests per second" load rps 1 "%.0f"
    row "$RAW_EARLIER" "Streaming: RSS just before the load, MiB" stream preload_tree_rss_kb 1024 "%.1f"
    row "$RAW_EARLIER" "Streaming: peak RSS, MiB" stream peak_tree_rss_kb 1024 "%.1f"
    row "$RAW_EARLIER" "Streaming: RSS 30 s after, MiB" stream after_tree_rss_kb 1024 "%.1f"
    row "$RAW_EARLIER" "Streaming: lifetime peak RSS (kernel), MiB" stream kernel_max_rss_bytes 1048576 "%.1f"
    row "$RAW_EARLIER" "Streaming: requests per second" stream rps 1 "%.0f"
    row "$RAW_EARLIER" "Lifetime peak memory footprint (kernel), idle runs, MiB" idle kernel_peak_footprint_bytes 1048576 "%.1f"
    row "$RAW_EARLIER" "Start to first 200 from the health URL, ms (9 starts)" '*' cold_start_ms 1 "%.0f"
    printf '| Errors / requests, all load and stream runs | %s / %s | %s / %s |\n' \
      "$(values "$RAW_EARLIER" sluice '*' errors | total)" "$(values "$RAW_EARLIER" sluice '*' requests | total)" \
      "$(values "$RAW_EARLIER" litellm '*' errors | total)" "$(values "$RAW_EARLIER" litellm '*' requests | total)"
  fi
} >"$BENCH_DIR/summary.md"

cat "$BENCH_DIR/environment.txt"
echo
cat "$BENCH_DIR/summary.md"
