package testupstream

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func getJSON(t *testing.T, s *Server, path string, h map[string]string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", s.URL()+path, nil)
	for k, v := range h {
		req.Header.Set(k, v)
	}
	resp, err := s.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body map[string]any
	json.NewDecoder(resp.Body).Decode(&body)
	return resp.StatusCode, body
}

func TestBillingEndpoints(t *testing.T) {
	s := New()
	defer s.Close()
	day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	s.AddDailyCost(Anthropic, day.Add(3*time.Hour), 1_234_560)
	s.AddDailyCost(OpenAI, day, 60_000)

	st, body := getJSON(t, s, AnthropicCostPath+"?starting_at=2026-10-01T00:00:00Z&ending_at=2026-10-03T00:00:00Z", antH)
	data, _ := body["data"].([]any)
	if st != 200 || len(data) != 2 || body["has_more"] != false {
		t.Fatalf("anthropic: %d %v", st, body)
	}
	r0 := data[0].(map[string]any)["results"].([]any)[0].(map[string]any)
	if r0["amount"] != "123.4560" || r0["currency"] != "USD" || len(data[1].(map[string]any)["results"].([]any)) != 0 {
		t.Fatalf("anthropic results: %v", data)
	}

	st, body = getJSON(t, s, OpenAICostPath+"?start_time=1790812800&end_time=1790899200&limit=1", oaiH)
	data, _ = body["data"].([]any)
	amt := data[0].(map[string]any)["results"].([]any)[0].(map[string]any)["amount"].(map[string]any)
	if st != 200 || len(data) != 1 || amt["value"] != 0.06 || amt["currency"] != "usd" {
		t.Fatalf("openai: %d %v", st, body)
	}

	// Validation the real APIs do.
	if st, _ := getJSON(t, s, AnthropicCostPath+"?starting_at=2026-10-01T00:00:00Z", map[string]string{"x-api-key": "k"}); st != 400 {
		t.Errorf("missing anthropic-version: %d", st)
	}
	if st, _ := getJSON(t, s, AnthropicCostPath+"?starting_at=2026-10-01T00:00:00Z&limit=32", antH); st != 400 {
		t.Errorf("limit 32: %d", st)
	}
	if st, _ := getJSON(t, s, OpenAICostPath, oaiH); st != 400 {
		t.Errorf("missing start_time: %d", st)
	}
	if st, _ := getJSON(t, s, OpenAICostPath+"?start_time=1", nil); st != 401 {
		t.Errorf("no key: %d", st)
	}

	if st, _ := getJSON(t, s, OpenAICreditGrantsPath, oaiH); st != 403 {
		t.Errorf("grants default: %d", st)
	}
	s.SetCreditGrants(10_000_000, 2_500_000)
	if st, body := getJSON(t, s, OpenAICreditGrantsPath, oaiH); st != 200 || body["total_available"] != 7.5 {
		t.Errorf("grants: %d %v", st, body)
	}
	if n := len(s.Requests(OpenAI)); n != 5 {
		t.Errorf("recorded %d openai billing requests, want 5", n)
	}

	s.Reset()
	if st, _ := getJSON(t, s, OpenAICreditGrantsPath, oaiH); st != 403 {
		t.Errorf("grants after reset: %d", st)
	}
	_, body = getJSON(t, s, AnthropicCostPath+"?starting_at=2026-10-01T00:00:00Z&ending_at=2026-10-02T00:00:00Z", antH)
	if res := body["data"].([]any)[0].(map[string]any)["results"].([]any); len(res) != 0 {
		t.Errorf("costs after reset: %v", res)
	}
}
