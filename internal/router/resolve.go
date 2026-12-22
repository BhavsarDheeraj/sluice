package router

import (
	"regexp"
	"slices"
	"strings"

	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// Route kinds; they match store.Alias.Kind.
const (
	KindChat      = "chat"
	KindEmbedding = "embedding"
)

// Route is a resolved client model: the alias (or direct ref) and its
// upstream targets in failover order.
type Route struct {
	Alias   string
	Kind    string
	Targets []core.Target
}

var directRef = regexp.MustCompile(`^(anthropic|openai)/([A-Za-z0-9][A-Za-z0-9._:-]{0,127})$`)

// Resolve maps the client's model to a Route and enforces the identity's
// allowed_models. The caller checks Route.Kind against its endpoint (Open and
// Embed also refuse the wrong kind with 400 invalid_model).
func (r *Router) Resolve(id *store.Identity, model string) (Route, *core.GatewayError) {
	if id == nil {
		return Route{}, core.Errf(401, "invalid_api_key", "Invalid API key.")
	}
	allowed := id.App.AllowedModels
	if id.Key.AllowedModels != nil {
		allowed = id.Key.AllowedModels
	}
	name := model
	if name == "" || name == "default" {
		name = id.App.DefaultModel
	}

	if m := directRef.FindStringSubmatch(name); m != nil {
		if !slices.Contains(allowed, name) && !slices.Contains(allowed, m[1]+"/*") {
			return Route{}, notAllowed(model)
		}
		kind := KindChat
		if m[1] == "openai" && strings.HasPrefix(m[2], "text-embedding-") {
			kind = KindEmbedding
		}
		return Route{Alias: name, Kind: kind, Targets: []core.Target{{Provider: m[1], Model: m[2]}}}, nil
	}

	a, ok := r.st.AliasFor(name)
	if !ok {
		a, ok = r.st.AliasFor(strings.ToLower(name))
	}
	if !ok {
		e := core.Errf(404, "model_not_found", "The model `%s` does not exist or you do not have access to it.", model)
		e.Param = "model"
		return Route{}, e
	}
	if len(allowed) > 0 && !slices.Contains(allowed, a.Alias) {
		return Route{}, notAllowed(model)
	}
	rt := Route{Alias: a.Alias, Kind: a.Kind, Targets: make([]core.Target, 0, len(a.Targets))}
	for _, t := range a.Targets {
		rt.Targets = append(rt.Targets, core.Target{Provider: t.Provider, Model: t.Model})
	}
	return rt, nil
}

func notAllowed(model string) *core.GatewayError {
	e := core.Errf(403, "model_not_allowed", "The model `%s` is not allowed for this API key.", model)
	e.Param = "model"
	return e
}

func wrongKind(route Route, want string) *core.GatewayError {
	e := core.Errf(400, "invalid_model", "The model `%s` is a %s model and cannot be used on this endpoint (needs %s).", route.Alias, route.Kind, want)
	e.Param = "model"
	return e
}
