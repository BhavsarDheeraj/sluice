package api

import (
	"strings"
	"testing"

	"github.com/BhavsarDheeraj/sluice/internal/store"
)

func TestPromptCacheKey(t *testing.T) {
	id := func(app, key string) *store.Identity {
		return &store.Identity{App: store.App{ID: app}, Key: store.APIKey{ID: key}}
	}
	a := promptCacheKey(id("app_1", "key_1"), "")
	if a != promptCacheKey(id("app_1", "key_1"), "") || !strings.HasPrefix(a, "gw-") || len(a) > 64 {
		t.Fatalf("not stable or malformed: %q", a)
	}
	for name, other := range map[string]string{
		"other key":       promptCacheKey(id("app_1", "key_2"), ""),
		"other app":       promptCacheKey(id("app_2", "key_1"), ""),
		"client key":      promptCacheKey(id("app_1", "key_1"), "tenant-7"),
		"client key app2": promptCacheKey(id("app_2", "key_1"), "tenant-7"),
	} {
		if other == a {
			t.Errorf("%s shares the default key", name)
		}
	}
	// One client value is shared across keys of the same app, never across apps.
	if promptCacheKey(id("app_1", "key_1"), "t") != promptCacheKey(id("app_1", "key_2"), "t") {
		t.Error("client key should be app-wide")
	}
	if strings.Contains(promptCacheKey(id("app_1", "key_1"), "tenant-7"), "tenant") {
		t.Error("client value sent as written")
	}
}
