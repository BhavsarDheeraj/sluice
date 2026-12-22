package telegram

import (
	"fmt"
	"html"
	"strconv"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// h escapes user-provided text for parse_mode HTML.
func h(s string) string { return html.EscapeString(s) }

// when formats a ms epoch for messages in loc (SLUICE_TIMEZONE), to the
// minute and with the zone's abbreviation: "5 Mar 2026 09:30 EST".
func when(ms int64, loc *time.Location) string {
	return time.UnixMilli(ms).In(loc).Format("2 Jan 2006 15:04 MST")
}

// day is the calendar date of a ms epoch in loc.
func day(ms int64, loc *time.Location) string { return time.UnixMilli(ms).In(loc).Format("2 Jan 2006") }

// cb builds callback_data "op|request|arg" (at most 64 bytes: request ids
// are 40, ops 2, args at most 20).
func cb(op, id, arg string) string { return op + "|" + id + "|" + arg }

func parseCB(data string) (op, id, arg string) {
	parts := strings.SplitN(data, "|", 3)
	for len(parts) < 3 {
		parts = append(parts, "")
	}
	return parts[0], parts[1], parts[2]
}

// requestHeader is the header every message about a request starts with.
func requestHeader(q store.AccessRequest, loc *time.Location) string {
	var b strings.Builder
	if q.Kind == "app" {
		b.WriteString("🆕 <b>New app request</b>")
	} else {
		b.WriteString("🔑 <b>Key request</b>")
	}
	b.WriteString("\n<b>From:</b> " + h(q.Email))
	if q.Kind == "app" {
		b.WriteString("\n<b>New app:</b> " + h(q.AppName))
	} else {
		b.WriteString("\n<b>App:</b> " + h(q.AppName))
	}
	if q.Reason != "" {
		b.WriteString("\n<b>Reason:</b> " + h(q.Reason))
	}
	b.WriteString("\n<b>Filed:</b> " + when(q.CreatedAt, loc))
	return b.String()
}

// decidedText is a request's message once it is no longer pending.
func decidedText(q store.AccessRequest, loc *time.Location) string {
	at := ""
	if q.DecidedAt != nil {
		at = " · " + when(*q.DecidedAt, loc)
	}
	var tail string
	switch q.Status {
	case "approved":
		tail = "✅ <b>Approved</b> by " + h(q.DecidedBy) + at
	case "rejected":
		tail = "❌ <b>Rejected</b> by " + h(q.DecidedBy) + at
	case "cancelled":
		tail = "↩️ <b>Withdrawn</b> by the requester" + at
	default:
		tail = "<b>" + h(q.Status) + "</b>" + at
	}
	if q.DecisionNote != "" {
		tail += "\n<b>Note:</b> " + h(q.DecisionNote)
	}
	return requestHeader(q, loc) + "\n\n" + tail
}

// requestKeyboard is a pending request's Approve / Customize / Reject row.
func requestKeyboard(id string) *Keyboard {
	return &Keyboard{InlineKeyboard: [][]Button{{
		{Text: "✅ Approve", CallbackData: cb("ok", id, "")},
		{Text: "⚙️ Customize", CallbackData: cb("cu", id, "")},
		{Text: "❌ Reject", CallbackData: cb("rj", id, "")},
	}}}
}

func rejectKeyboard(id string) *Keyboard {
	return &Keyboard{InlineKeyboard: [][]Button{
		{{Text: "🚫 Reject without reason", CallbackData: cb("rn", id, "")}},
		{{Text: "↩ Back", CallbackData: cb("bk", id, "")}},
	}}
}

// ---------- the Customize panel ----------

// appRef is an app offered as the target of a new-app request.
type appRef struct {
	ID   string `json:"i"`
	Name string `json:"n"`
}

// draft is the approval an admin is building in one chat. Index callbacks
// (models, apps, default models) point into the snapshots taken when the
// panel opened, so callback_data stays short.
type draft struct {
	MessageID int64    `json:"m"`
	Expiry    string   `json:"e"` // 7d 30d 90d 1y nv
	Models    []string `json:"mo"`
	Budget    *int64   `json:"b"` // micros; nil = none
	RPM       *int     `json:"r"` // nil = none
	AppID     string   `json:"a"` // new-app request: an existing app instead of creating one
	AppName   string   `json:"an"`
	DefModel  string   `json:"dm"` // new app's default model
	Aliases   []string `json:"al"` // every alias (model toggles)
	Chat      []string `json:"ca"` // chat aliases (default model)
	Apps      []appRef `json:"ap"` // active apps (new-app requests)
	View      string   `json:"v"`  // "" (main), "apps" or "dm"
	Page      int      `json:"p"`
}

var expiries = []struct{ code, label string }{{"7d", "7d"}, {"30d", "30d"}, {"90d", "90d"}, {"1y", "1y"}, {"nv", "Never"}}

// expiryDur is an expiry code's lifetime; ok false for "never".
func expiryDur(code string) (time.Duration, bool) {
	switch code {
	case "7d":
		return 7 * 24 * time.Hour, true
	case "30d":
		return 30 * 24 * time.Hour, true
	case "1y":
		return 365 * 24 * time.Hour, true
	case "nv":
		return 0, false
	default:
		return 90 * 24 * time.Hour, true
	}
}

func expiryLabel(code string, now time.Time, loc *time.Location) string {
	d, ok := expiryDur(code)
	if !ok {
		return "never"
	}
	return fmt.Sprintf("%d days (until %s)", int(d.Hours()/24), day(now.Add(d).UnixMilli(), loc))
}

var budgets = []int64{10, 50, 200}
var rpms = []int{30, 60, 300}

func money(micros int64) string {
	v := float64(micros) / 1e6
	if v == float64(int64(v)) {
		return "$" + strconv.FormatInt(int64(v), 10)
	}
	return "$" + strconv.FormatFloat(v, 'f', 2, 64)
}

func mark(on bool, label string) string {
	if on {
		return "• " + label
	}
	return label
}

func modelsLabel(models []string) string {
	if len(models) == 0 {
		return "all"
	}
	return strings.Join(models, ", ")
}

// draftSummary lists the settings a key will be issued with.
func draftSummary(q store.AccessRequest, d *draft, now time.Time, loc *time.Location) string {
	var b strings.Builder
	b.WriteString("\n\n⚙️ <b>Key settings</b>")
	b.WriteString("\n<b>Expiry:</b> " + expiryLabel(d.Expiry, now, loc))
	b.WriteString("\n<b>Models:</b> " + h(modelsLabel(d.Models)))
	if d.Budget == nil {
		b.WriteString("\n<b>Budget:</b> none")
	} else {
		b.WriteString("\n<b>Budget:</b> " + money(*d.Budget) + "/month")
	}
	if d.RPM == nil {
		b.WriteString("\n<b>RPM limit:</b> none")
	} else {
		b.WriteString(fmt.Sprintf("\n<b>RPM limit:</b> %d/min", *d.RPM))
	}
	if q.Kind == "app" {
		if d.AppID == "" {
			b.WriteString("\n<b>App:</b> create “" + h(q.AppName) + "” (default model " + h(orNone(d.DefModel)) + ")")
		} else {
			b.WriteString("\n<b>App:</b> existing “" + h(d.AppName) + "”")
		}
	} else {
		b.WriteString("\n<b>App:</b> " + h(q.AppName))
	}
	return b.String()
}

func orNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}

const appsPerPage = 8

func clipLabel(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}

// panelKeyboard is the Customize panel for the draft's current view.
func panelKeyboard(q store.AccessRequest, d *draft) *Keyboard {
	id := q.ID
	var rows [][]Button
	switch d.View {
	case "apps":
		rows = append(rows, []Button{{Text: mark(d.AppID == "", "Create “"+clipLabel(q.AppName, 30)+"”"), CallbackData: cb("ta", id, "n")}})
		pages := (len(d.Apps) + appsPerPage - 1) / appsPerPage
		page := min(max(d.Page, 0), max(pages-1, 0))
		for i := page * appsPerPage; i < min(len(d.Apps), (page+1)*appsPerPage); i++ {
			a := d.Apps[i]
			rows = append(rows, []Button{{Text: mark(d.AppID == a.ID, clipLabel(a.Name, 40)), CallbackData: cb("ta", id, strconv.Itoa(i))}})
		}
		if pages > 1 {
			var nav []Button
			if page > 0 {
				nav = append(nav, Button{Text: "◀", CallbackData: cb("pg", id, strconv.Itoa(page-1))})
			}
			nav = append(nav, Button{Text: fmt.Sprintf("%d/%d", page+1, pages), CallbackData: cb("nop", id, "")})
			if page < pages-1 {
				nav = append(nav, Button{Text: "▶", CallbackData: cb("pg", id, strconv.Itoa(page+1))})
			}
			rows = append(rows, nav)
		}
		rows = append(rows, []Button{{Text: "↩ Done", CallbackData: cb("vw", id, "main")}})
	case "dm":
		var row []Button
		for i, a := range d.Chat {
			row = append(row, Button{Text: mark(d.DefModel == a, clipLabel(a, 24)), CallbackData: cb("dm", id, strconv.Itoa(i))})
			if len(row) == 2 {
				rows, row = append(rows, row), nil
			}
		}
		if row != nil {
			rows = append(rows, row)
		}
		rows = append(rows, []Button{{Text: "↩ Done", CallbackData: cb("vw", id, "main")}})
	default:
		var ex []Button
		for _, e := range expiries {
			ex = append(ex, Button{Text: mark(d.Expiry == e.code, e.label), CallbackData: cb("ex", id, e.code)})
		}
		rows = append(rows, ex)
		row := []Button{{Text: mark(len(d.Models) == 0, "All models"), CallbackData: cb("mo", id, "a")}}
		for i, a := range d.Aliases {
			if len(row) == 3 {
				rows, row = append(rows, row), nil
			}
			row = append(row, Button{Text: mark(contains(d.Models, a), clipLabel(a, 20)), CallbackData: cb("mo", id, strconv.Itoa(i))})
		}
		rows = append(rows, row)
		bu := []Button{{Text: mark(d.Budget == nil, "No budget"), CallbackData: cb("bu", id, "0")}}
		custom := d.Budget != nil
		for _, v := range budgets {
			on := d.Budget != nil && *d.Budget == v*1_000_000
			custom = custom && !on
			bu = append(bu, Button{Text: mark(on, "$"+strconv.FormatInt(v, 10)), CallbackData: cb("bu", id, strconv.FormatInt(v, 10))})
		}
		bu = append(bu, Button{Text: mark(custom, "✏️ $"), CallbackData: cb("bu", id, "c")})
		rows = append(rows, bu)
		rp := []Button{{Text: mark(d.RPM == nil, "No RPM limit"), CallbackData: cb("rp", id, "0")}}
		custom = d.RPM != nil
		for _, v := range rpms {
			on := d.RPM != nil && *d.RPM == v
			custom = custom && !on
			rp = append(rp, Button{Text: mark(on, strconv.Itoa(v)+"/min"), CallbackData: cb("rp", id, strconv.Itoa(v))})
		}
		rp = append(rp, Button{Text: mark(custom, "✏️ RPM"), CallbackData: cb("rp", id, "c")})
		rows = append(rows, rp)
		if q.Kind == "app" {
			label := "📦 App: create “" + clipLabel(q.AppName, 24) + "” ▸"
			if d.AppID != "" {
				label = "📦 App: " + clipLabel(d.AppName, 30) + " ▸"
			}
			rows = append(rows, []Button{{Text: label, CallbackData: cb("vw", id, "apps")}})
			if d.AppID == "" {
				rows = append(rows, []Button{{Text: "🧠 Default model: " + clipLabel(orNone(d.DefModel), 24) + " ▸", CallbackData: cb("vw", id, "dm")}})
			}
		}
		rows = append(rows, []Button{{Text: "✅ Issue key", CallbackData: cb("is", id, "")}, {Text: "↩ Back", CallbackData: cb("bk", id, "")}})
	}
	return &Keyboard{InlineKeyboard: rows}
}

func contains(l []string, v string) bool {
	for _, x := range l {
		if x == v {
			return true
		}
	}
	return false
}

// secretText is the message carrying a freshly issued key.
func secretText(q store.AccessRequest, app store.App, k store.APIKey, secret string, ttl time.Duration, emailed []string, loc *time.Location) string {
	var b strings.Builder
	b.WriteString("🔑 <b>API key for " + h(q.Email) + "</b>")
	b.WriteString("\n<b>App:</b> " + h(app.Name))
	b.WriteString("\n<b>Key:</b> " + h(k.Name) + " (<code>" + h(k.Prefix) + "…</code>)")
	if k.ExpiresAt == nil {
		b.WriteString("\n<b>Expires:</b> never")
	} else {
		b.WriteString("\n<b>Expires:</b> " + day(*k.ExpiresAt, loc))
	}
	if k.MonthlyBudgetMicros == nil {
		b.WriteString("\n<b>Budget:</b> none")
	} else {
		b.WriteString("\n<b>Budget:</b> " + money(*k.MonthlyBudgetMicros) + "/month")
	}
	if k.RPMLimit == nil {
		b.WriteString("\n<b>RPM limit:</b> none")
	} else {
		b.WriteString(fmt.Sprintf("\n<b>RPM limit:</b> %d/min", *k.RPMLimit))
	}
	b.WriteString("\n<b>Models:</b> " + h(modelsLabel(k.AllowedModels)))
	b.WriteString("\n\n<tg-spoiler><code>" + h(secret) + "</code></tg-spoiler>")
	if len(emailed) > 0 {
		b.WriteString("\n\n📧 Emailing it to " + h(emailed[0]))
		if len(emailed) > 1 {
			b.WriteString(", cc " + h(strings.Join(emailed[1:], ", ")))
		}
		b.WriteString(".")
	}
	b.WriteString(fmt.Sprintf("\n\nTap to reveal, then copy. This message deletes itself in %d minutes. %s can also see the key on the Requests page of the gateway console.",
		int(ttl.Minutes()), h(q.Email)))
	return b.String()
}

const helpText = `I let gateway admins approve access requests from Telegram.

/pending: list open requests, with Approve, Customize and Reject buttons
/unlink: stop getting requests in this chat
/help: this message

To link a chat, open the gateway console, go to Settings → Telegram and click <b>Link my Telegram</b>.`
