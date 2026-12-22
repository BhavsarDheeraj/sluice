package portal

import (
	"encoding/csv"
	"net/http"
	"strconv"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// exportUsage streams the request log matching the usage filters as CSV
// (metadata only, like the log itself). Members get only their own events,
// without upstream account columns.
func (p *Portal) exportUsage(w http.ResponseWriter, r *http.Request, s *store.Session) error {
	f, err := p.scopedFilter(r, s)
	if err != nil {
		return err
	}
	member := s.Role == "member"
	head := []string{"id", "started_at_utc", "app_id", "app", "user_id", "user", "key_id", "key", "model", "provider",
		"upstream_model", "status", "error_code", "attempts", "stream", "duration_ms", "input_tokens", "output_tokens",
		"cached_tokens", "cache_write_tokens", "reasoning_tokens", "total_tokens", "web_searches", "cost_usd"}
	if !member {
		head = append(head, "account_id", "account")
	}
	name := "sluice-usage-" + time.Now().UTC().Format("20060102-150405") + ".csv"
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	cw := csv.NewWriter(w)
	if err := cw.Write(head); err != nil {
		return nil // client gone
	}
	n := func(v *int) string {
		if v == nil {
			return ""
		}
		return strconv.Itoa(*v)
	}
	str := func(v *string) string {
		if v == nil {
			return ""
		}
		return *v
	}
	truncated, err := p.st.UsageEvents(r.Context(), f, func(e store.UsageEventRow) error {
		cost := ""
		if e.CostMicros != nil {
			cost = strconv.FormatFloat(float64(*e.CostMicros)/1e6, 'f', 6, 64)
		}
		row := []string{e.ID, time.UnixMilli(e.StartedAt).UTC().Format(time.RFC3339Nano), e.AppID, safeCell(e.AppName),
			str(e.UserID), safeCell(e.UserName), str(e.KeyID), safeCell(e.KeyName), safeCell(e.Model), e.Provider,
			safeCell(e.UpstreamModel), strconv.Itoa(e.Status), safeCell(e.ErrorCode), strconv.Itoa(e.Attempts),
			strconv.FormatBool(e.Stream), strconv.FormatInt(e.DurationMS, 10), n(e.InputTokens), n(e.OutputTokens),
			n(e.CachedTokens), n(e.CacheWriteTokens), n(e.ReasoningTokens), n(e.TotalTokens), n(e.WebSearches), cost}
		if !member {
			row = append(row, e.AccountID, safeCell(e.AccountName))
		}
		return cw.Write(row)
	})
	if err == nil && truncated {
		err = cw.Write([]string{"# truncated: narrow the filters to export more than " + strconv.Itoa(store.UsageExportLimit) + " rows"})
	}
	cw.Flush()
	if err != nil {
		p.log.Warn("portal: usage export", "err", err)
	}
	return nil // headers are sent; an error page cannot follow
}

// safeCell keeps a spreadsheet from running a name such as "=cmd()" as a
// formula.
func safeCell(v string) string {
	if v != "" && (v[0] == '=' || v[0] == '+' || v[0] == '-' || v[0] == '@' || v[0] == '\t' || v[0] == '\r') {
		return "'" + v
	}
	return v
}
