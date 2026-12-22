package mail

import (
	"bytes"
	"fmt"
	"html/template"
	"strconv"
	"strings"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

type keyEmail struct {
	Request   store.AccessRequest
	App       store.App
	Key       store.APIKey
	Secret    string
	By        store.Actor
	PublicURL string
	CC        []string
	Loc       *time.Location // zone the times are shown in; nil = UTC
}

type row struct{ Label, Value string }

type keyView struct {
	Greeting, Lead string
	Reason, Note   string
	Secret         string
	Rows           []row
	BaseURL        string
	ConsoleURL     string
	Curl           string
	CC             string
	Reply          bool // replies reach the approver
}

// when formats a ms epoch in loc with its zone abbreviation, for example
// "5 Mar 2026, 09:30 EST" (a zone without one reads "+04").
func when(ms int64, loc *time.Location) string {
	if loc == nil {
		loc = time.UTC
	}
	return time.UnixMilli(ms).In(loc).Format("2 Jan 2006, 15:04 MST")
}

func usd(micros int64) string {
	v := float64(micros) / 1e6
	if v == float64(int64(v)) {
		return "$" + strconv.FormatInt(int64(v), 10)
	}
	return "$" + strconv.FormatFloat(v, 'f', 2, 64)
}

func via(v string) string {
	switch v {
	case store.ViaTelegram:
		return "from Telegram"
	case store.ViaPortal:
		return "in the gateway console"
	}
	return ""
}

func firstName(email string) string {
	parts := strings.FieldsFunc(strings.SplitN(email, "@", 2)[0], func(r rune) bool { return r == '.' || r == '_' || r == '-' || r == '+' })
	if len(parts) == 0 {
		return "there"
	}
	return strings.ToUpper(parts[0][:1]) + parts[0][1:]
}

func roleLabel(r string) string {
	switch r {
	case "superadmin":
		return "owner"
	case "":
		return ""
	}
	return r
}

func (e keyEmail) view() keyView {
	q, k := e.Request, e.Key
	approver := strings.ToLower(e.By.Email)
	if r := roleLabel(e.By.Role); r != "" && approver != "" {
		approver += " (" + r + ")"
	}
	lead := fmt.Sprintf("Your request for an API key on %s has been approved", e.App.Name)
	if approver != "" {
		lead += " by " + approver
	}
	if v := via(e.By.Via); v != "" {
		lead += " " + v
	}
	lead += "."
	v := keyView{Greeting: "Hi " + firstName(q.Email) + ",", Lead: lead, Reason: q.Reason, Note: q.DecisionNote, Secret: e.Secret,
		CC: strings.Join(e.CC, ", "), Reply: e.By.Email != "" && !strings.EqualFold(e.By.Email, q.Email)}
	expires := "Never"
	if k.ExpiresAt != nil {
		expires = when(*k.ExpiresAt, e.Loc)
	}
	budget := "No limit"
	if k.MonthlyBudgetMicros != nil {
		budget = usd(*k.MonthlyBudgetMicros) + " per month"
	}
	rpm := "No limit"
	if k.RPMLimit != nil {
		rpm = strconv.Itoa(*k.RPMLimit) + " requests per minute"
	}
	models := "All models the app allows"
	if len(k.AllowedModels) > 0 {
		models = strings.Join(k.AllowedModels, ", ")
	} else if len(e.App.AllowedModels) > 0 {
		models = strings.Join(e.App.AllowedModels, ", ")
	}
	v.Rows = []row{{"App", e.App.Name}, {"Key name", k.Name}, {"Key prefix", k.Prefix + "…"}, {"Expires", expires},
		{"Monthly budget", budget}, {"Rate limit", rpm}, {"Models", models}, {"Approved", when(k.CreatedAt, e.Loc)}}
	model := e.App.DefaultModel
	if len(k.AllowedModels) > 0 {
		model = k.AllowedModels[0]
	}
	if model == "" {
		model = "balanced"
	}
	if e.PublicURL != "" {
		v.BaseURL = e.PublicURL + "/v1"
		v.ConsoleURL = e.PublicURL + "/platform#access-requests"
		v.Curl = "curl " + v.BaseURL + "/chat/completions \\\n  -H \"Authorization: Bearer $SLUICE_API_KEY\" \\\n  -H \"Content-Type: application/json\" \\\n" +
			"  -d '{\"model\": \"" + model + "\", \"messages\": [{\"role\": \"user\", \"content\": \"Hello\"}]}'"
	}
	return v
}

var keyHTML = template.Must(template.New("key").Parse(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width"></head>
<body style="margin:0;padding:0;background:#f4f5f7;font-family:-apple-system,Segoe UI,Roboto,Helvetica,Arial,sans-serif;color:#1f2329">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="background:#f4f5f7;padding:24px 12px"><tr><td align="center">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="max-width:600px;background:#ffffff;border:1px solid #e3e5e8;border-radius:10px">
<tr><td style="padding:24px 28px 8px">
<div style="font-size:13px;font-weight:600;letter-spacing:.04em;color:#5b6170;text-transform:uppercase">Sluice</div>
<h1 style="margin:8px 0 0;font-size:20px;line-height:1.35">Your API key is ready</h1>
</td></tr>
<tr><td style="padding:8px 28px 0;font-size:15px;line-height:1.6">
<p style="margin:12px 0">{{.Greeting}}</p>
<p style="margin:12px 0">{{.Lead}}</p>
{{if .Reason}}<p style="margin:12px 0;color:#5b6170">Your reason: “{{.Reason}}”</p>{{end}}
{{if .Note}}<p style="margin:12px 0;padding:10px 12px;background:#f6f7f9;border-left:3px solid #5b6170">Note from the approver: {{.Note}}</p>{{end}}
</td></tr>
<tr><td style="padding:8px 28px 0">
<div style="font-size:13px;font-weight:600;color:#5b6170;margin:12px 0 6px">API key</div>
<div style="font-family:SFMono-Regular,Menlo,Consolas,monospace;font-size:14px;word-break:break-all;background:#0f1115;color:#e6e8eb;padding:14px 16px;border-radius:8px">{{.Secret}}</div>
<div style="font-size:13px;color:#8a1f11;margin:8px 0 0">Keep it secret: don't commit it, paste it into chats or share it. If it leaks, ask an admin to revoke it.</div>
</td></tr>
<tr><td style="padding:16px 28px 0">
<table role="presentation" width="100%" cellpadding="0" cellspacing="0" style="font-size:14px;border-collapse:collapse">
{{range .Rows}}<tr><td style="padding:7px 0;border-bottom:1px solid #eef0f2;color:#5b6170;width:38%">{{.Label}}</td><td style="padding:7px 0;border-bottom:1px solid #eef0f2">{{.Value}}</td></tr>
{{end}}</table>
</td></tr>
{{if .BaseURL}}<tr><td style="padding:16px 28px 0;font-size:15px;line-height:1.6">
<div style="font-size:13px;font-weight:600;color:#5b6170;margin:0 0 6px">How to use it</div>
<p style="margin:0 0 8px">The gateway speaks the OpenAI API. Point any OpenAI-compatible client at <code style="background:#f1f2f4;padding:1px 5px;border-radius:4px">{{.BaseURL}}</code> and use this key as the API key.</p>
<pre style="margin:0;font-family:SFMono-Regular,Menlo,Consolas,monospace;font-size:12.5px;line-height:1.5;white-space:pre-wrap;word-break:break-all;background:#f6f7f9;border:1px solid #e3e5e8;padding:12px 14px;border-radius:8px">{{.Curl}}</pre>
</td></tr>
<tr><td style="padding:20px 28px 0">
<a href="{{.ConsoleURL}}" style="display:inline-block;background:#1f2329;color:#ffffff;text-decoration:none;font-size:14px;font-weight:600;padding:10px 16px;border-radius:7px">Open your requests</a>
<div style="font-size:13px;color:#5b6170;margin:8px 0 0">You can see this key again on the Requests page while it is active.</div>
</td></tr>{{end}}
<tr><td style="padding:24px 28px 24px;font-size:12px;line-height:1.6;color:#8a8f98">
Sent automatically by Sluice when your request was approved.{{if .CC}} Copied to {{.CC}}.{{end}}{{if .Reply}} Reply to this email to reach the approver.{{end}}
</td></tr>
</table></td></tr></table></body></html>`))

func renderKeyEmail(e keyEmail) Message {
	v := e.view()
	var t strings.Builder
	t.WriteString(v.Greeting + "\n\n" + v.Lead + "\n")
	if v.Reason != "" {
		t.WriteString("Your reason: \"" + v.Reason + "\"\n")
	}
	if v.Note != "" {
		t.WriteString("Note from the approver: " + v.Note + "\n")
	}
	t.WriteString("\nAPI key:\n" + v.Secret + "\n\nKeep it secret: don't commit it, paste it into chats or share it. If it leaks, ask an admin to revoke it.\n\n")
	for _, r := range v.Rows {
		t.WriteString(r.Label + ": " + r.Value + "\n")
	}
	if v.BaseURL != "" {
		t.WriteString("\nHow to use it: the gateway speaks the OpenAI API. Set the base URL to " + v.BaseURL + " and use this key as the API key.\n\n" +
			v.Curl + "\n\nSee this key again on the Requests page while it is active: " + v.ConsoleURL + "\n")
	}
	t.WriteString("\n--\nSent automatically by Sluice when your request was approved.")
	if v.CC != "" {
		t.WriteString(" Copied to " + v.CC + ".")
	}
	if v.Reply {
		t.WriteString(" Reply to this email to reach the approver.")
	}
	t.WriteString("\n")
	var h bytes.Buffer
	if err := keyHTML.Execute(&h, v); err != nil {
		h.Reset() // plain text still goes out
	}
	return Message{Subject: "Your API key for " + e.App.Name + " is ready", Text: t.String(), HTML: h.String()}
}

func renderTestEmail(publicURL, from string) Message {
	text := "This is a test email from Sluice, sent from " + from + ".\n\nWhen an admin approves an access request, the requester gets their API key by email from this address, with the owner and the approving admin copied.\n"
	if publicURL != "" {
		text += "\nConsole: " + publicURL + "/platform\n"
	}
	html := "<p>" + strings.ReplaceAll(template.HTMLEscapeString(text), "\n\n", "</p><p>") + "</p>"
	return Message{Subject: "Sluice test email", Text: text, HTML: html}
}
