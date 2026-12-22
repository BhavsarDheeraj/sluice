// Command loadgen is the helper for the RSS benchmark. It uses only the Go
// standard library (plus one libproc call on macOS, see footprint_darwin.go).
// Subcommands:
//
//	loadgen now
//	    Print the current time in Unix nanoseconds.
//	loadgen waitready -url U [-t0 NS] [-timeout 120s]
//	    Poll U every 2 ms until it answers 200, then print the milliseconds
//	    elapsed since t0 (default: since this command started).
//	loadgen sample -pid P [-interval 500ms] [-count N] -out FILE
//	    Every interval, append
//	    "unix_ms,main_rss_kb,tree_rss_kb,nprocs,main_footprint_kb,tree_footprint_kb"
//	    to FILE. RSS comes from `ps -o rss= -p <pid>`; the tree is P plus
//	    every descendant found with `pgrep -P`. The footprint columns are the
//	    macOS physical footprint (what Activity Monitor shows as Memory: the
//	    process's own dirty pages, including those the kernel has compressed
//	    or swapped out); they are NA on other systems or without cgo.
//	    Stops after N samples, on SIGTERM, or when P is gone.
//	loadgen load -url U -key K [-model fast] [-n 2000] [-c 20] [-stream]
//	    Send n OpenAI-style chat completions with c concurrent keep-alive
//	    workers and print key=value results. A request counts as ok only if
//	    it returns 200 and a well-formed body (a non-empty assistant message,
//	    or for -stream at least one content delta and the final [DONE]).
//	loadgen count -url FAKE_BASE
//	    Print how many Anthropic Messages requests the fake upstream recorded.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) < 2 {
		fatal("usage: loadgen now|waitready|sample|load|count [flags]")
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "now":
		fmt.Println(time.Now().UnixNano())
	case "waitready":
		waitReady(args)
	case "sample":
		sample(args)
	case "load":
		load(args)
	case "count":
		count(args)
	default:
		fatal("unknown subcommand " + os.Args[1])
	}
}

func fatal(msg string) {
	fmt.Fprintln(os.Stderr, "loadgen:", msg)
	os.Exit(1)
}

// ---------- waitready ----------

func waitReady(args []string) {
	started := time.Now()
	fs := flag.NewFlagSet("waitready", flag.ExitOnError)
	url := fs.String("url", "", "health URL that must answer 200")
	t0 := fs.Int64("t0", 0, "start time in Unix nanoseconds (0 = now)")
	timeout := fs.Duration("timeout", 120*time.Second, "give up after this long")
	fs.Parse(args)
	if *t0 != 0 {
		started = time.Unix(0, *t0)
	}
	// A fresh connection per probe: a probe must not hang on a half-started server.
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	deadline := time.Now().Add(*timeout)
	for time.Now().Before(deadline) {
		resp, err := client.Get(*url)
		if err == nil {
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == 200 {
				fmt.Printf("%.1f\n", float64(time.Since(started).Microseconds())/1000)
				return
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
	fatal("not ready within " + timeout.String() + ": " + *url)
}

// ---------- sample ----------

func psRSS(pids []string) (kb []int64) {
	out, err := exec.Command("ps", "-o", "rss=", "-p", strings.Join(pids, ",")).Output()
	if err != nil {
		return nil // ps exits 1 when none of the pids exist
	}
	for _, f := range strings.Fields(string(out)) {
		if n, err := strconv.ParseInt(f, 10, 64); err == nil {
			kb = append(kb, n)
		}
	}
	return kb
}

// descendants returns every live descendant of pid (children, grandchildren, ...).
func descendants(pid string) []string {
	var all []string
	queue := []string{pid}
	for len(queue) > 0 {
		out, _ := exec.Command("pgrep", "-P", queue[0]).Output()
		queue = queue[1:]
		kids := strings.Fields(string(out))
		all = append(all, kids...)
		queue = append(queue, kids...)
	}
	return all
}

func sample(args []string) {
	fs := flag.NewFlagSet("sample", flag.ExitOnError)
	pid := fs.Int("pid", 0, "process to sample")
	interval := fs.Duration("interval", 500*time.Millisecond, "time between samples")
	n := fs.Int("count", 0, "stop after this many samples (0 = until stopped)")
	out := fs.String("out", "", "CSV file to append to")
	fs.Parse(args)
	if *pid == 0 || *out == "" {
		fatal("sample needs -pid and -out")
	}
	f, err := os.OpenFile(*out, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		fatal(err.Error())
	}
	defer f.Close()
	if st, _ := f.Stat(); st != nil && st.Size() == 0 {
		fmt.Fprintln(f, "unix_ms,main_rss_kb,tree_rss_kb,nprocs,main_footprint_kb,tree_footprint_kb")
	}
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt, syscall.SIGTERM)
	root := strconv.Itoa(*pid)
	tick := time.NewTicker(*interval)
	defer tick.Stop()
	for taken := 0; *n == 0 || taken < *n; taken++ {
		now := time.Now().UnixMilli()
		mainKB := psRSS([]string{root})
		if len(mainKB) == 0 {
			return // the process is gone
		}
		tree, procs := mainKB[0], 1
		mainFP := footprintKB(*pid)
		treeFP := mainFP
		if kids := descendants(root); len(kids) > 0 {
			for _, kb := range psRSS(kids) {
				tree += kb
				procs++
			}
			for _, kid := range kids {
				k, _ := strconv.Atoi(kid)
				if fp := footprintKB(k); fp >= 0 && treeFP >= 0 {
					treeFP += fp
				}
			}
		}
		fmt.Fprintf(f, "%d,%d,%d,%d,%s,%s\n", now, mainKB[0], tree, procs, kbOrNA(mainFP), kbOrNA(treeFP))
		if *n != 0 && taken+1 >= *n {
			return
		}
		select {
		case <-tick.C:
		case <-stop:
			return
		}
	}
}

func kbOrNA(kb int64) string {
	if kb < 0 {
		return "NA"
	}
	return strconv.FormatInt(kb, 10)
}

// ---------- load ----------

func load(args []string) {
	fs := flag.NewFlagSet("load", flag.ExitOnError)
	url := fs.String("url", "", "chat completions URL")
	key := fs.String("key", "", "bearer token")
	model := fs.String("model", "fast", "model name sent by the client")
	n := fs.Int("n", 2000, "total requests")
	c := fs.Int("c", 20, "concurrent workers")
	stream := fs.Bool("stream", false, "ask for a streamed (SSE) reply")
	fs.Parse(args)
	if *url == "" || *key == "" {
		fatal("load needs -url and -key")
	}
	body := map[string]any{
		"model":      *model,
		"max_tokens": 64,
		"messages":   []map[string]string{{"role": "user", "content": "Say hello in five words"}},
	}
	if *stream {
		body["stream"] = true
	}
	payload, _ := json.Marshal(body)

	client := &http.Client{
		Timeout: 60 * time.Second,
		Transport: &http.Transport{
			MaxIdleConns:        *c,
			MaxIdleConnsPerHost: *c,
			MaxConnsPerHost:     *c,
		},
	}
	var (
		next      atomic.Int64
		mu        sync.Mutex
		latencies = make([]time.Duration, 0, *n)
		statuses  = map[string]int{}
		firstErr  string
		ok        int
	)
	record := func(d time.Duration, status string, good bool, detail string) {
		mu.Lock()
		defer mu.Unlock()
		latencies = append(latencies, d)
		statuses[status]++
		if good {
			ok++
		} else if firstErr == "" {
			firstErr = status + ": " + detail
		}
	}
	started := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < *c; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for next.Add(1) <= int64(*n) {
				t := time.Now()
				req, _ := http.NewRequest("POST", *url, bytes.NewReader(payload))
				req.Header.Set("Authorization", "Bearer "+*key)
				req.Header.Set("Content-Type", "application/json")
				resp, err := client.Do(req)
				if err != nil {
					record(time.Since(t), "transport_error", false, err.Error())
					continue
				}
				raw, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				status := strconv.Itoa(resp.StatusCode)
				good, detail := err == nil && resp.StatusCode == 200, ""
				if good {
					good, detail = validBody(raw, *stream)
				} else if err != nil {
					detail = err.Error()
				} else {
					detail = truncate(string(raw), 300)
				}
				if resp.StatusCode == 200 && !good {
					status = "200_bad_body"
				}
				record(time.Since(t), status, good, detail)
			}
		}()
	}
	wg.Wait()
	elapsed := time.Since(started)

	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	pct := func(p float64) float64 {
		if len(latencies) == 0 {
			return 0
		}
		i := int(p*float64(len(latencies))+0.5) - 1
		i = max(0, min(len(latencies)-1, i))
		return float64(latencies[i].Microseconds()) / 1000
	}
	fmt.Printf("requests=%d\n", len(latencies))
	fmt.Printf("concurrency=%d\n", *c)
	fmt.Printf("stream=%t\n", *stream)
	fmt.Printf("ok=%d\n", ok)
	fmt.Printf("errors=%d\n", len(latencies)-ok)
	fmt.Printf("duration_s=%.3f\n", elapsed.Seconds())
	fmt.Printf("rps=%.1f\n", float64(len(latencies))/elapsed.Seconds())
	fmt.Printf("p50_ms=%.2f\n", pct(0.50))
	fmt.Printf("p95_ms=%.2f\n", pct(0.95))
	fmt.Printf("p99_ms=%.2f\n", pct(0.99))
	fmt.Printf("max_ms=%.2f\n", pct(1))
	keys := make([]string, 0, len(statuses))
	for k := range statuses {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fmt.Printf("status_%s=%d\n", k, statuses[k])
	}
	if firstErr != "" {
		fmt.Printf("first_error=%s\n", strings.ReplaceAll(firstErr, "\n", " "))
	}
}

// validBody checks that a 200 reply really carries a completion.
func validBody(raw []byte, stream bool) (bool, string) {
	if !stream {
		var out struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
		}
		if err := json.Unmarshal(raw, &out); err != nil {
			return false, "not JSON: " + truncate(string(raw), 200)
		}
		if len(out.Choices) == 0 || out.Choices[0].Message.Content == "" {
			return false, "no assistant content: " + truncate(string(raw), 200)
		}
		return true, ""
	}
	deltas, done := 0, false
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(make([]byte, 0, 64<<10), 4<<20)
	for sc.Scan() {
		data, isData := strings.CutPrefix(sc.Text(), "data: ")
		if !isData {
			continue
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(data), &chunk) == nil && len(chunk.Choices) > 0 && chunk.Choices[0].Delta.Content != "" {
			deltas++
		}
	}
	if !done || deltas == 0 {
		return false, fmt.Sprintf("stream had %d content deltas, done=%t", deltas, done)
	}
	return true, ""
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// ---------- count ----------

func count(args []string) {
	fs := flag.NewFlagSet("count", flag.ExitOnError)
	url := fs.String("url", "", "fake upstream base URL")
	fs.Parse(args)
	resp, err := http.Get(*url + "/_requests?provider=anthropic")
	if err != nil {
		fatal(err.Error())
	}
	defer resp.Body.Close()
	var reqs []struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&reqs); err != nil {
		fatal(err.Error())
	}
	n := 0
	for _, r := range reqs {
		if r.Path == "/v1/messages" {
			n++
		}
	}
	fmt.Println(n)
}
