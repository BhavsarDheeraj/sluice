package billingsession

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

// billingFixture is the sanitized shape observed in the Console; every value
// is synthetic.
const billingFixture = `{"currency":"USD","amount":20500,"amount_without_scoped_credits":500,
	"promo_tranches":[{"name":"API credit","currency":"USD","remaining_amount_minor_units":19999,
	"expires_at":"2030-12-22T00:00:00Z","scope":{"kind":"scoped","applies_to":[{"product":"api","model_family":null,"model_version":null}]}}]}`

func fixture(t *testing.T) map[string]any {
	t.Helper()
	v, ok := parseJSON([]byte(billingFixture)).(map[string]any)
	if !ok {
		t.Fatal("fixture")
	}
	return v
}

func flightScripts(value any) []string {
	record := "e3:" + mustJSON(map[string]any{"ok": true, "value": value}) + "\n"
	var out []string
	for _, part := range []string{record[:33], record[33:]} {
		out = append(out, "self.__next_f.push("+mustJSON([]any{1, part})+")")
	}
	return out
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func TestBillingRecordReadsStreamedJSONAndExcludesRestricted(t *testing.T) {
	want := fixture(t)
	var plain any
	json.Unmarshal([]byte(billingFixture), &plain)
	data, err := billingRecord(append([]string{"globalThis.mustNotRun = true;", `self.__next_f.push([1,"0:[\"$\",\"div\"]\n"])`}, flightScripts(plain)...))
	if err != nil || mustJSON(data) != mustJSON(want) {
		t.Fatalf("record = %v %v", data, err)
	}
	v, err := normalizeBilling(data, "org", json.Number("64"), 123)
	if err != nil {
		t.Fatal(err)
	}
	if v.PurchasedMicros != 5_000_000 || v.UnpaidMicros != 640_000 || v.ObservedAt != 123 || v.Currency != "USD" || v.OrganizationID != "org" ||
		len(v.Promotions) != 1 || v.Promotions[0].RemainingMicros != 199_990_000 || !v.Promotions[0].APIEligible || v.Promotions[0].ExpiresAt != 1924128000000 {
		t.Fatalf("snapshot = %+v", v)
	}
	for _, scope := range []string{
		`null`, `{"kind":"scoped","applies_to":[{"product":"claude_code","model_family":null,"model_version":null}]}`,
		`{"kind":"scoped","applies_to":[{"product":"api","model_family":"opus","model_version":null}]}`,
		`{"kind":"scoped","applies_to":[{"product":"api"}]}`, `{"kind":"other"}`,
	} {
		value := fixture(t)
		value["promo_tranches"].([]any)[0].(map[string]any)["scope"] = parseJSON([]byte(scope))
		if v, err := normalizeBilling(value, "org", json.Number("0"), 1); err != nil || v.Promotions[0].APIEligible {
			t.Errorf("%s counted as API credit: %+v %v", scope, v, err)
		}
	}
	value := fixture(t)
	value["promo_tranches"].([]any)[0].(map[string]any)["scope"] = map[string]any{"kind": "unscoped"}
	value["promo_tranches"].([]any)[0].(map[string]any)["expires_at"] = nil
	if v, err := normalizeBilling(value, "org", json.Number("0"), 1); err != nil || !v.Promotions[0].APIEligible || v.Promotions[0].ExpiresAt != 0 {
		t.Errorf("unscoped, no expiry: %+v %v", v, err)
	}
}

// An organization that spent past its credit reports a negative balance
// together with the same amount invoiced.
func TestOverdrawnBalance(t *testing.T) {
	value := fixture(t)
	value["amount_without_scoped_credits"] = json.Number("-201")
	value["promo_tranches"] = []any{}
	v, err := normalizeBilling(value, "org", json.Number("201"), 1)
	if err != nil || v.PurchasedMicros != -2_010_000 || v.UnpaidMicros != 2_010_000 || v.Available(1) != -2_010_000 {
		t.Fatalf("%+v %v", v, err)
	}
}

func TestMalformedBalanceIsRejectedNotZero(t *testing.T) {
	_, err := billingRecord([]string{`self.__next_f.push([1, "x:bad"])`})
	wantCode(t, err, CodeLayoutChanged)
	_, err = billingRecord(nil)
	wantCode(t, err, CodeLayoutChanged)
	for _, amount := range []any{nil, json.Number("-1.5"), json.Number("-1e12"), json.Number("1.2"), json.Number("9007199254740991"), "500", true} {
		value := fixture(t)
		value["amount_without_scoped_credits"] = amount
		_, err := normalizeBilling(value, "org", json.Number("0"), 1)
		wantCode(t, err, CodeLayoutChanged)
	}
	for name, mutate := range map[string]func(map[string]any){
		"missing amount": func(v map[string]any) { delete(v, "amount_without_scoped_credits") },
		"currency":       func(v map[string]any) { v["currency"] = "EUR" },
		"tranches":       func(v map[string]any) { v["promo_tranches"] = nil },
		"bad expiry":     func(v map[string]any) { v["promo_tranches"].([]any)[0].(map[string]any)["expires_at"] = "bad" },
		"missing expiry": func(v map[string]any) { delete(v["promo_tranches"].([]any)[0].(map[string]any), "expires_at") },
		"grant currency": func(v map[string]any) { v["promo_tranches"].([]any)[0].(map[string]any)["currency"] = "EUR" },
		"grant name":     func(v map[string]any) { v["promo_tranches"].([]any)[0].(map[string]any)["name"] = 5 },
		"grant remaining": func(v map[string]any) {
			v["promo_tranches"].([]any)[0].(map[string]any)["remaining_amount_minor_units"] = json.Number("-5")
		},
	} {
		value := fixture(t)
		mutate(value)
		if _, err := normalizeBilling(value, "org", json.Number("0"), 1); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := normalizeBilling(fixture(t), "org", nil, 1); err == nil {
		t.Error("missing unpaid amount accepted")
	}
}

func TestOrganizationFromHTML(t *testing.T) {
	for _, h := range []string{
		"<body>Organization ID: " + strings.ToUpper(org) + "</body>",
		"<body><dt>Organization&nbsp;ID</dt><dd>:</dd> <dd>" + org + "</dd></body>",
		"<body>Organization ID&#58; " + org + "</body>",
		`<script>self.__next_f.push([1,"{\"label\":\"Organization ID\",\"value\":\"` + org + `\"}"])</script>`,
	} {
		if got, err := organizationFromHTML(h); err != nil || got != org {
			t.Errorf("%s = %q %v", h, got, err)
		}
	}
	_, err := organizationFromHTML("<button>Continue with email</button>")
	wantCode(t, err, CodeLoginRequired)
	_, err = organizationFromHTML("<title>Log in</title><body>Welcome</body>")
	wantCode(t, err, CodeLoginRequired)
	_, err = organizationFromHTML("<body>Settings</body>")
	wantCode(t, err, CodeLayoutChanged)
	if got := visibleHTML("<style>x{}</style><p>a&amp;b &lt;c&gt; &#x41;&#66; &#1114112;</p>"); strings.TrimSpace(got) != "a&b <c> AB" {
		t.Errorf("visible = %q", got)
	}
}

// The fake upstream's Flight scripts parse like the Console's.
func TestFakeFlightScriptParses(t *testing.T) {
	var plain any
	json.Unmarshal([]byte(billingFixture), &plain)
	data, err := billingFromHTML("<html>" + testupstream.FlightScript(plain) + "</html>")
	if err != nil || !reflect.DeepEqual(mustJSON(data), mustJSON(fixture(t))) {
		t.Fatalf("%v %v", data, err)
	}
}

func TestPromotionExpiryFormats(t *testing.T) {
	const want = 1924128000000 // 2030-12-22T00:00:00Z
	for _, exp := range []string{
		"2030-12-22T00:00:00Z", "2030-12-22T00:00:00.000Z", "2030-12-22T05:30:00+05:30",
		"2030-12-22T00:00:00", "2030-12-22T00:00:00.123", "2030-12-22 00:00:00+00:00",
		"2030-12-22 00:00:00", "2030-12-22T00:00", "2030-12-22",
	} {
		value := fixture(t)
		value["promo_tranches"].([]any)[0].(map[string]any)["expires_at"] = exp
		v, err := normalizeBilling(value, "org", json.Number("0"), 1)
		if err != nil {
			t.Errorf("%s: %v", exp, err)
			continue
		}
		if got := v.Promotions[0].ExpiresAt; got != want && got != want+123 {
			t.Errorf("%s: expires_at = %d", exp, got)
		}
	}
	for _, exp := range []string{"bad", "2030-13-01", "22/12/2030", ""} {
		value := fixture(t)
		value["promo_tranches"].([]any)[0].(map[string]any)["expires_at"] = exp
		_, err := normalizeBilling(value, "org", json.Number("0"), 1)
		wantCode(t, err, CodeLayoutChanged)
	}
}
