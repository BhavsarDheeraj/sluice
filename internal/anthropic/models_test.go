package anthropic

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

func TestListModelsPaginates(t *testing.T) {
	var afters []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("x-api-key") != "sk-ant" || r.Header.Get("anthropic-version") == "" {
			t.Errorf("got %s headers %v", r.URL.Path, r.Header)
		}
		afters = append(afters, r.URL.Query().Get("after_id"))
		if r.URL.Query().Get("after_id") == "" {
			w.Write([]byte(`{"data":[{"id":"claude-opus-5-5","display_name":"Claude Opus 5.5"}],"has_more":true,"last_id":"claude-opus-5-5"}`))
			return
		}
		w.Write([]byte(`{"data":[{"id":"claude-haiku-5-5","display_name":"Claude Haiku 5.5"}],"has_more":false,"last_id":"claude-haiku-5-5"}`))
	}))
	defer ts.Close()
	got, err := New(ts.Client()).ListModels(context.Background(), core.Account{BaseURL: ts.URL, APIKey: "sk-ant"})
	if err != nil {
		t.Fatal(err)
	}
	want := []core.ModelInfo{{ID: "claude-opus-5-5", DisplayName: "Claude Opus 5.5", Kind: "chat"}, {ID: "claude-haiku-5-5", DisplayName: "Claude Haiku 5.5", Kind: "chat"}}
	if !reflect.DeepEqual(got, want) || !reflect.DeepEqual(afters, []string{"", "claude-opus-5-5"}) {
		t.Fatalf("got %+v, after_ids %v", got, afters)
	}
}
