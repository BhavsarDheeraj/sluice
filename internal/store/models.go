package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"slices"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/pricing"
)

func defaultPrices() []Price { return pricing.Defaults() }

var (
	aliasRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,63}$`)
	modelRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)
)

// ---------- aliases ----------

func scanAlias(r scanner) (Alias, error) {
	var a Alias
	var targets string
	err := r.Scan(&a.Alias, &a.Description, &a.Kind, &targets, &a.Builtin, &a.UpdatedAt)
	if err == nil {
		err = json.Unmarshal([]byte(targets), &a.Targets)
	}
	return a, err
}

func (s *Store) ListAliases(ctx context.Context) ([]Alias, error) {
	return queryAll(ctx, s.db, scanAlias, "SELECT alias, description, kind, targets, builtin, updated_at FROM model_aliases ORDER BY builtin DESC, alias")
}

// AliasFor looks an alias up (exact, case-sensitive) in the in-memory cache.
func (s *Store) AliasFor(name string) (Alias, bool) {
	a, ok := (*s.aliases.Load())[name]
	return a, ok
}

// Aliases returns the cached aliases, sorted by name.
func (s *Store) Aliases() []Alias {
	m := *s.aliases.Load()
	out := make([]Alias, 0, len(m))
	for _, a := range m {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b Alias) int { return strings.Compare(a.Alias, b.Alias) })
	return out
}

func (s *Store) reloadAliases(ctx context.Context) error {
	list, err := s.ListAliases(ctx)
	if err != nil {
		return err
	}
	m := make(map[string]Alias, len(list))
	for _, a := range list {
		m[a.Alias] = a
	}
	s.aliases.Store(&m)
	return nil
}

// UpsertAlias creates or replaces an alias. Builtin is preserved from the
// existing row (seeded rows stay builtin after edits).
func (s *Store) UpsertAlias(ctx context.Context, a Alias) (Alias, error) {
	a.Alias = strings.TrimSpace(a.Alias)
	if !aliasRe.MatchString(a.Alias) || a.Alias == "default" || directRef.MatchString(a.Alias) ||
		strings.HasPrefix(a.Alias, "anthropic/") || strings.HasPrefix(a.Alias, "openai/") {
		return Alias{}, invalid("alias", "Alias must be 1-64 letters, digits or ._:/- , not \"default\" and not a provider/model reference.")
	}
	var err error
	if a.Description, err = text("description", "Description", a.Description, 500, false); err != nil {
		return Alias{}, err
	}
	if a.Kind != "chat" && a.Kind != "embedding" {
		return Alias{}, invalid("kind", "Kind must be chat or embedding.")
	}
	if len(a.Targets) == 0 || len(a.Targets) > 8 {
		return Alias{}, invalid("targets", "An alias needs between 1 and 8 targets.")
	}
	for i, t := range a.Targets {
		if err := validProvider(t.Provider); err != nil {
			return Alias{}, invalid("targets", "Target %d: provider must be anthropic or openai.", i+1)
		}
		if !modelRe.MatchString(t.Model) {
			return Alias{}, invalid("targets", "Target %d: invalid model id %q.", i+1, t.Model)
		}
		if a.Kind == "embedding" && t.Provider != "openai" {
			return Alias{}, invalid("targets", "Embedding aliases can only target openai models.")
		}
		if i > 0 && t.Provider == "anthropic" && a.Targets[i-1].Provider != "anthropic" {
			return Alias{}, invalid("targets", "Anthropic targets must come before OpenAI targets: OpenAI is used only once every Anthropic account is used up.")
		}
	}
	if a.Kind == "embedding" {
		var n int
		if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM apps WHERE default_model = ?", a.Alias).Scan(&n); err != nil {
			return Alias{}, err
		}
		if n > 0 {
			return Alias{}, conflict("kind", "An app uses this alias as its default chat model.")
		}
	}
	targets, _ := json.Marshal(a.Targets)
	now := s.ms()
	if err := s.db.QueryRowContext(ctx, `INSERT INTO model_aliases (alias, description, targets, kind, builtin, created_at, updated_at)
		VALUES (?, ?, ?, ?, 0, ?, ?) ON CONFLICT(alias) DO UPDATE SET description = excluded.description,
		targets = excluded.targets, kind = excluded.kind, updated_at = excluded.updated_at RETURNING builtin`,
		a.Alias, a.Description, string(targets), a.Kind, now, now).Scan(&a.Builtin); err != nil {
		return Alias{}, err
	}
	a.UpdatedAt = now
	return a, s.reloadAliases(ctx)
}

// DeleteAlias removes an alias unless an app uses it as default_model.
func (s *Store) DeleteAlias(ctx context.Context, alias string) error {
	var n int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM apps WHERE default_model = ?", alias).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return conflict("alias", "Alias %q is the default model of %d app(s); change them first.", alias, n)
	}
	res, err := s.db.ExecContext(ctx, "DELETE FROM model_aliases WHERE alias = ?", alias)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notFound("Alias")
	}
	return s.reloadAliases(ctx)
}

// ---------- prices ----------

const priceCols = `model, provider, input_micros, output_micros, cache_read_micros, cache_write_micros, long_threshold,
	long_input_micros, long_output_micros, long_cache_read_micros, long_cache_write_micros, updated_at`

func scanPrice(r scanner) (Price, error) {
	var p Price
	var th sql.Null[int]
	var li, lo, lr, lw sql.Null[int64]
	err := r.Scan(&p.Model, &p.Provider, &p.InputMicros, &p.OutputMicros, &p.CacheReadMicros, &p.CacheWriteMicros,
		&th, &li, &lo, &lr, &lw, &p.UpdatedAt)
	p.LongThreshold, p.LongInputMicros, p.LongOutputMicros = ptrOf(th), ptrOf(li), ptrOf(lo)
	p.LongCacheReadMicros, p.LongCacheWriteMicros = ptrOf(lr), ptrOf(lw)
	return p, err
}

func (s *Store) ListPrices(ctx context.Context) ([]Price, error) {
	return queryAll(ctx, s.db, scanPrice, "SELECT "+priceCols+" FROM model_prices ORDER BY provider, model")
}

// PriceFor returns the cached price of an upstream model id.
func (s *Store) PriceFor(model string) (Price, bool) {
	p, ok := (*s.prices.Load())[model]
	return p, ok
}

func (s *Store) reloadPrices(ctx context.Context) error {
	list, err := s.ListPrices(ctx)
	if err != nil {
		return err
	}
	m := make(map[string]Price, len(list))
	for _, p := range list {
		m[p.Model] = p
	}
	s.prices.Store(&m)
	return nil
}

func (s *Store) UpsertPrice(ctx context.Context, p Price) (Price, error) {
	p.Model = strings.TrimSpace(p.Model)
	if !modelRe.MatchString(p.Model) {
		return Price{}, invalid("model", "Invalid model id.")
	}
	if err := validProvider(p.Provider); err != nil {
		return Price{}, err
	}
	for _, v := range []*int64{&p.InputMicros, &p.OutputMicros, &p.CacheReadMicros, &p.CacheWriteMicros,
		p.LongInputMicros, p.LongOutputMicros, p.LongCacheReadMicros, p.LongCacheWriteMicros} {
		if v != nil && (*v < 0 || *v > 1_000_000_000) {
			return Price{}, invalid("price", "Prices must be between 0 and 1000 USD per 1M tokens.")
		}
	}
	if p.LongThreshold != nil && *p.LongThreshold <= 0 {
		return Price{}, invalid("long_threshold", "Long-context threshold must be positive.")
	}
	if p.LongThreshold == nil {
		p.LongInputMicros, p.LongOutputMicros, p.LongCacheReadMicros, p.LongCacheWriteMicros = nil, nil, nil, nil
	}
	p.UpdatedAt = s.ms()
	_, err := s.db.ExecContext(ctx, `INSERT INTO model_prices (`+priceCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(model) DO UPDATE SET provider = excluded.provider, input_micros = excluded.input_micros,
		output_micros = excluded.output_micros, cache_read_micros = excluded.cache_read_micros,
		cache_write_micros = excluded.cache_write_micros, long_threshold = excluded.long_threshold,
		long_input_micros = excluded.long_input_micros, long_output_micros = excluded.long_output_micros,
		long_cache_read_micros = excluded.long_cache_read_micros, long_cache_write_micros = excluded.long_cache_write_micros,
		updated_at = excluded.updated_at`,
		p.Model, p.Provider, p.InputMicros, p.OutputMicros, p.CacheReadMicros, p.CacheWriteMicros, nullable(p.LongThreshold),
		nullable(p.LongInputMicros), nullable(p.LongOutputMicros), nullable(p.LongCacheReadMicros), nullable(p.LongCacheWriteMicros), p.UpdatedAt)
	if err != nil {
		return Price{}, err
	}
	return p, s.reloadPrices(ctx)
}

func (s *Store) DeletePrice(ctx context.Context, model string) error {
	res, err := s.db.ExecContext(ctx, "DELETE FROM model_prices WHERE model = ?", model)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return notFound("Price")
	}
	return s.reloadPrices(ctx)
}
