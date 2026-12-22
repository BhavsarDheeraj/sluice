# Memory benchmark

Measures the resident memory of Sluice and of a LiteLLM proxy, idle and under a small load, against the local fake upstream. Nothing here calls a real LLM API. The results and their caveats are in the main [README](../README.md#small-on-purpose).

```sh
# From the repository root: the binaries under test and the load generator.
go build -o bench/sluice ./cmd/sluice
go build -o bench/fakeupstream ./cmd/fakeupstream
go build -o bench/mksession ./test/e2e/mksession
(cd bench/loadgen && go build -o loadgen .)

# LiteLLM in its own virtualenv (any Python it has wheels for).
python3.12 -m venv bench/venv-litellm && bench/venv-litellm/bin/pip install 'litellm[proxy]'

bench/run-sluice.sh      # idle, load and stream, three fresh processes each
bench/run-litellm.sh     # the same against LiteLLM; never run both at once
bench/summarize.sh       # medians and ranges from bench/raw/
```

Each script starts a fresh fake upstream and a fresh gateway per run, waits until it is healthy, and samples memory with `ps` (the process and its children) while the kernel's own peak figure comes from `/usr/bin/time -l`. `REQUESTS`, `CONCURRENCY`, `REPS` and the ports can be set in the environment; see the top of each script. The scripts were written for macOS; on Linux the `time` flag and the footprint sampling differ.
