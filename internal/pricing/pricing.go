// Package pricing holds the per-model price table shape, the built-in seed
// prices, and the cost function. Prices are integer micro-USD per 1M tokens.
package pricing

import (
	"log/slog"
	"sync"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

// Price is one model_prices row. The long-tier fields are nil when the model
// has no long-context surcharge; a nil long rate falls back to the base rate.
type Price struct {
	Model                string `json:"model"`
	Provider             string `json:"provider"`
	InputMicros          int64  `json:"input_micros"`
	OutputMicros         int64  `json:"output_micros"`
	CacheReadMicros      int64  `json:"cache_read_micros"`
	CacheWriteMicros     int64  `json:"cache_write_micros"`
	LongThreshold        *int   `json:"long_threshold"`
	LongInputMicros      *int64 `json:"long_input_micros"`
	LongOutputMicros     *int64 `json:"long_output_micros"`
	LongCacheReadMicros  *int64 `json:"long_cache_read_micros"`
	LongCacheWriteMicros *int64 `json:"long_cache_write_micros"`
	UpdatedAt            int64  `json:"updated_at"`
}

// Cost returns the price of one request in micro-USD, rounded up. When the
// whole prompt (Input, which includes cache reads and writes) exceeds
// LongThreshold, every token category is billed at the long rate.
func Cost(p Price, u core.Usage) int64 {
	in, out, read, write := p.InputMicros, p.OutputMicros, p.CacheReadMicros, p.CacheWriteMicros
	if p.LongThreshold != nil && u.InputTokens > *p.LongThreshold {
		pick := func(long *int64, base int64) int64 {
			if long != nil {
				return *long
			}
			return base
		}
		in, out = pick(p.LongInputMicros, in), pick(p.LongOutputMicros, out)
		read, write = pick(p.LongCacheReadMicros, read), pick(p.LongCacheWriteMicros, write)
	}
	cached, cacheWrite := max(u.CachedTokens, 0), max(u.CacheWriteTokens, 0)
	uncached := max(u.InputTokens-cached-cacheWrite, 0)
	sum := int64(uncached)*in + int64(cached)*read + int64(cacheWrite)*write + int64(max(u.OutputTokens, 0))*out
	return (sum+999_999)/1_000_000 + int64(max(u.WebSearches, 0))*WebSearchMicros
}

// WebSearchMicros is the price of one provider web search: Anthropic and
// OpenAI both charge $10 per 1,000 searches, on top of tokens.
const WebSearchMicros = 10_000

// Lookup is satisfied by *store.Store.
type Lookup interface {
	PriceFor(model string) (Price, bool)
}

var warned sync.Map

// CostOf prices u for an upstream model. A model missing from the table costs
// 0 and is logged once per process.
func CostOf(l Lookup, model string, u core.Usage, log *slog.Logger) int64 {
	p, ok := l.PriceFor(model)
	if !ok {
		if _, seen := warned.LoadOrStore(model, true); !seen && log != nil {
			log.Warn("no price for model; cost recorded as 0", "model", model)
		}
		return 0
	}
	return Cost(p, u)
}

// usd converts dollars per 1M tokens to micros; only used for the seed table.
func usd(d float64) int64 { return int64(d*1_000_000 + 0.5) }

func ptr[T any](v T) *T { return &v }

// Defaults is the built-in price table seeded into model_prices.
func Defaults() []Price {
	flat := func(model, provider string, in, out, read, write float64) Price {
		return Price{Model: model, Provider: provider, InputMicros: usd(in), OutputMicros: usd(out), CacheReadMicros: usd(read), CacheWriteMicros: usd(write)}
	}
	long := func(p Price, threshold int, in, out, read, write float64) Price {
		p.LongThreshold = ptr(threshold)
		p.LongInputMicros, p.LongOutputMicros = ptr(usd(in)), ptr(usd(out))
		p.LongCacheReadMicros, p.LongCacheWriteMicros = ptr(usd(read)), ptr(usd(write))
		return p
	}
	return []Price{
		flat("claude-opus-5-5", "anthropic", 4, 20, 0.20, 5),
		flat("claude-sonnet-5-5", "anthropic", 2, 10, 0.10, 2.50),
		long(flat("claude-haiku-5-5", "anthropic", 0.10, 0.50, 0.01, 0.125), 100_000, 0.50, 2.50, 0.05, 0.625),
		long(flat("gpt-6.2-sol", "openai", 2, 10, 0.10, 2.50), 272_000, 4, 15, 0.20, 5),
		long(flat("gpt-6.1-terra", "openai", 1, 5, 0.05, 1.25), 272_000, 2, 7.50, 0.10, 2.50),
		long(flat("gpt-6-luna", "openai", 0.10, 0.50, 0.01, 0.125), 272_000, 0.20, 0.75, 0.02, 0.25),
		flat("text-embedding-3-small", "openai", 0.02, 0, 0, 0),
		flat("text-embedding-3-large", "openai", 0.13, 0, 0, 0),
	}
}
