package pricing

import (
	"bytes"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

func byModel(t *testing.T, model string) Price {
	t.Helper()
	for _, p := range Defaults() {
		if p.Model == model {
			return p
		}
	}
	t.Fatalf("no default price for %s", model)
	return Price{}
}

func TestCost(t *testing.T) {
	tests := []struct {
		name  string
		model string
		u     core.Usage
		want  int64
	}{
		{"zero usage", "claude-opus-5-5", core.Usage{}, 0},
		// 1M in at $4 + 1M out at $20
		{"opus plain", "claude-opus-5-5", core.Usage{InputTokens: 1_000_000, OutputTokens: 1_000_000}, 24_000_000},
		// 1000 uncached*2 + 0 ... sonnet: 1000 in = 2000 micros, 500 out = 5000 micros
		{"sonnet small", "claude-sonnet-5-5", core.Usage{InputTokens: 1000, OutputTokens: 500}, 7000},
		// input 10_000 of which 6_000 cached and 2_000 written: 2000*2 + 6000*0.1 + 2000*2.5 + 0 = 4000+600+5000
		{"sonnet cache", "claude-sonnet-5-5", core.Usage{InputTokens: 10_000, CachedTokens: 6000, CacheWriteTokens: 2000}, 9600},
		// one token of haiku input = 0.1 micro, rounds up to 1
		{"round up", "claude-haiku-5-5", core.Usage{InputTokens: 1}, 1},
		{"haiku at threshold is base", "claude-haiku-5-5", core.Usage{InputTokens: 100_000, OutputTokens: 1000}, 10_000 + 500},
		// above threshold the whole request is long: 100_001*0.5 + 1000*2.5 = 50000.5+2500 -> 52501
		{"haiku above threshold", "claude-haiku-5-5", core.Usage{InputTokens: 100_001, OutputTokens: 1000}, 52_501},
		// threshold counts cached tokens: 300k input (290k cached) on terra long: 10k*2 + 290k*0.1 + 0 = 20000+29000
		{"terra long via cache", "gpt-6.1-terra", core.Usage{InputTokens: 300_000, CachedTokens: 290_000}, 49_000},
		{"sol long write", "gpt-6.2-sol", core.Usage{InputTokens: 300_000, CacheWriteTokens: 300_000}, 1_500_000},
		{"embedding", "text-embedding-3-small", core.Usage{InputTokens: 1_000_000}, 20_000},
		{"inconsistent subsets clamp to zero uncached", "claude-sonnet-5-5", core.Usage{InputTokens: 10, CachedTokens: 20}, 2},
		{"reasoning is part of output", "gpt-6-luna", core.Usage{InputTokens: 0, OutputTokens: 2_000_000, ReasoningTokens: 1_000_000}, 1_000_000},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Cost(byModel(t, tt.model), tt.u); got != tt.want {
				t.Fatalf("Cost = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestLongFallsBackToBase(t *testing.T) {
	th := 10
	p := Price{InputMicros: 1_000_000, OutputMicros: 2_000_000, LongThreshold: &th, LongInputMicros: ptr(int64(3_000_000))}
	// 20 in at long $3 = 60, 10 out falls back to base $2 = 20
	if got := Cost(p, core.Usage{InputTokens: 20, OutputTokens: 10}); got != 80 {
		t.Fatalf("got %d", got)
	}
}

func TestDefaultsMicros(t *testing.T) {
	h := byModel(t, "claude-haiku-5-5")
	if h.InputMicros != 100_000 || h.CacheWriteMicros != 125_000 || h.CacheReadMicros != 10_000 || *h.LongCacheWriteMicros != 625_000 || *h.LongThreshold != 100_000 {
		t.Fatalf("haiku: %+v", h)
	}
	if n := len(Defaults()); n != 8 {
		t.Fatalf("defaults: %d", n)
	}
}

type table map[string]Price

func (t table) PriceFor(m string) (Price, bool) { p, ok := t[m]; return p, ok }

func TestCostOfWarnsOnce(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	tb := table{"m": {InputMicros: 1_000_000}}
	if got := CostOf(tb, "m", core.Usage{InputTokens: 5}, log); got != 5 {
		t.Fatalf("got %d", got)
	}
	missing := fmt.Sprintf("missing-model-%d", time.Now().UnixNano()) // warned is process-wide
	for range 3 {
		if got := CostOf(tb, missing, core.Usage{InputTokens: 5}, log); got != 0 {
			t.Fatalf("got %d", got)
		}
	}
	if n := strings.Count(buf.String(), missing); n != 1 {
		t.Fatalf("warned %d times: %s", n, buf.String())
	}
}
