package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/core"
)

func TestListModels(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer sk-test" {
			t.Errorf("got %s %s auth %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
		}
		w.Write([]byte(`{"object":"list","data":[{"id":"gpt-6-luna"},{"id":"whisper-1"},{"id":"text-embedding-3-small"},
			{"id":"gpt-realtime"},{"id":"o4-mini"},{"id":"gpt-image-2"},{"id":"dall-e-3"},{"id":"omni-moderation-latest"},{"id":"gpt-6.2-sol"},{"id":"gpt-live-1"}]}`))
	}))
	defer ts.Close()
	got, err := New(ts.Client()).ListModels(context.Background(), core.Account{BaseURL: ts.URL + "/v1", APIKey: "sk-test"})
	if err != nil {
		t.Fatal(err)
	}
	want := []core.ModelInfo{{ID: "gpt-6-luna", Kind: "chat"}, {ID: "gpt-6.2-sol", Kind: "chat"}, {ID: "o4-mini", Kind: "chat"}, {ID: "text-embedding-3-small", Kind: "embedding"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func TestListModelsError(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"error":{"message":"Incorrect API key provided","type":"invalid_request_error","code":"invalid_api_key"}}`))
	}))
	defer ts.Close()
	_, err := New(ts.Client()).ListModels(context.Background(), core.Account{BaseURL: ts.URL, APIKey: "bad"})
	if ue, ok := err.(*core.UpstreamError); !ok || ue.Kind != core.ErrAuth {
		t.Fatalf("err = %#v", err)
	}
}
