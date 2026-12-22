// Package api serves the OpenAI-compatible client API: /v1/chat/completions,
// /v1/responses, /v1/embeddings, /v1/models and /health.
package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"mime"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/BhavsarDheeraj/sluice/internal/config"
	"github.com/BhavsarDheeraj/sluice/internal/core"
	"github.com/BhavsarDheeraj/sluice/internal/pricing"
	"github.com/BhavsarDheeraj/sluice/internal/router"
	"github.com/BhavsarDheeraj/sluice/internal/store"
)

// Router resolves client models and runs requests against upstreams.
type Router interface {
	Resolve(*store.Identity, string) (router.Route, *core.GatewayError)
	Open(ctx context.Context, route router.Route, req *core.Request) (core.Stream, router.Result, error)
	Embed(ctx context.Context, route router.Route, body []byte) ([]byte, core.Usage, router.Result, error)
}

const (
	maxBodyBytes = 64 << 20
	// bodyChunk is the unit of the in-flight body budget a reader reserves.
	bodyChunk = 1 << 20
	// bodyReadTimeout bounds receiving a request body (64 MiB needs ~1.1 MB/s).
	bodyReadTimeout = 60 * time.Second
	// maxBodyInFlight bounds request bytes held across all requests (the
	// service runs under MemoryMax=256M; a parsed request roughly doubles).
	maxBodyInFlight = 96 << 20
	pingInterval    = 15 * time.Second
	shutdownGrace   = 25 * time.Second
)

var (
	errTimeout    = errors.New("gateway timeout")
	errShutdown   = errors.New("gateway shutting down")
	errClientGone = errors.New("client connection lost")
)

// Server is the client API.
type Server struct {
	// Version is reported by /health (the git sha).
	Version string
	// Images loads image parts; tests may replace its resolver and TLS.
	Images *ImageLoader

	cfg    config.Config
	st     *store.Store
	rt     Router
	log    *slog.Logger
	now    func() time.Time
	rpm    rateLimiter
	sem    *semaphore
	bodies *byteBudget
	ping   time.Duration

	active   atomic.Int64
	closing  atomic.Bool
	wg       sync.WaitGroup
	base     context.Context
	cancel   context.CancelFunc
	grace    time.Duration
	shutOnce sync.Once
	mu       sync.Mutex // orders closing against wg.Add
}

// New builds the API server.
func New(cfg config.Config, st *store.Store, rt Router, log *slog.Logger) *Server {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	base, cancel := context.WithCancelCause(context.Background())
	return &Server{
		Images: &ImageLoader{}, cfg: cfg, st: st, rt: rt, log: log, now: time.Now,
		sem: newSemaphore(cfg.MaxConcurrent, cfg.QueueTimeout), bodies: newByteBudget(maxBodyInFlight, cfg.QueueTimeout), ping: pingInterval,
		base: base, cancel: func() { cancel(errShutdown) }, grace: shutdownGrace,
	}
}

// Register mounts the API routes on mux.
func (s *Server) Register(mux *http.ServeMux) {
	mux.HandleFunc("/health", s.guard(false, s.health))
	mux.HandleFunc("/v1/", s.guard(true, s.v1))
}

// Shutdown refuses new requests, waits up to 25 s for in-flight ones and then
// cancels them; their streams end with a terminal error.
func (s *Server) Shutdown() {
	s.shutOnce.Do(func() {
		s.mu.Lock()
		s.closing.Store(true)
		s.mu.Unlock()
		done := make(chan struct{})
		go func() { s.wg.Wait(); close(done) }()
		t := time.NewTimer(s.grace)
		defer t.Stop()
		select {
		case <-done:
		case <-t.C:
			s.cancel()
			<-done
		}
		s.cancel()
	})
}

// guard applies the host allowlist and, for /v1, the browser-origin ban.
func (s *Server) guard(v1 bool, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if !s.cfg.HostAllowed(r.Host) {
			writeError(w, core.Errf(421, "misdirected_request", "Use the local gateway address or a configured public URL."))
			return
		}
		if v1 && r.Header.Get("Origin") != "" {
			writeError(w, core.Errf(403, "cors_not_allowed", "Browser requests are not allowed; call the gateway from your backend."))
			return
		}
		next(w, r)
	}
}

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		methodNotAllowed(w, "GET, HEAD")
		return
	}
	// ?deep=1 also checks the database answers, for deploy checks and monitors.
	if r.URL.Query().Get("deep") == "1" {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := s.st.Ping(ctx); err != nil {
			s.log.Error("health: database", "err", err)
			writeJSON(w, http.StatusServiceUnavailable, nil, map[string]any{"status": "error", "version": s.Version, "database": "unavailable"})
			return
		}
	}
	writeJSON(w, http.StatusOK, nil, map[string]any{"status": "ok", "version": s.Version, "active_requests": s.active.Load()})
}

func (s *Server) v1(w http.ResponseWriter, r *http.Request) {
	kind := ""
	switch r.URL.Path {
	case "/v1/chat/completions":
		kind = "chat"
	case "/v1/responses":
		kind = "responses"
	case "/v1/embeddings":
		kind = "embeddings"
	case "/v1/models":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, "GET")
			return
		}
		s.models(w, r)
		return
	default:
		writeError(w, core.Errf(404, "not_found", "Unknown endpoint. Supported: GET /v1/models, POST /v1/chat/completions, /v1/responses and /v1/embeddings."))
		return
	}
	if r.Method != http.MethodPost {
		methodNotAllowed(w, "POST")
		return
	}
	s.serve(w, r, kind)
}

func methodNotAllowed(w http.ResponseWriter, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, core.Errf(405, "method_not_allowed", "Use %s for this endpoint.", allow))
}

// authenticate maps the bearer (or x-api-key) secret to an identity.
func (s *Server) authenticate(r *http.Request) (*store.Identity, error) {
	secret := r.Header.Get("X-Api-Key")
	if h := r.Header.Get("Authorization"); h != "" {
		scheme, tok, _ := strings.Cut(h, " ")
		if strings.EqualFold(scheme, "Bearer") {
			secret = strings.TrimSpace(tok)
		}
	}
	unauthorized := core.Errf(401, "invalid_api_key", "A valid gateway API key is required (Authorization: Bearer <key>).")
	if secret == "" {
		return nil, unauthorized
	}
	id, err := s.st.AuthenticateKey(r.Context(), secret)
	if errors.Is(err, store.ErrKeyExpired) {
		return nil, core.Errf(401, "key_expired", "This gateway API key has expired. Ask an admin for a new key.")
	}
	if err != nil {
		return nil, err
	}
	if id == nil {
		return nil, unauthorized
	}
	return id, nil
}

func (s *Server) models(w http.ResponseWriter, r *http.Request) {
	id, err := s.authenticate(r)
	if err != nil {
		writeError(w, asGateway(err))
		return
	}
	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	data := []model{}
	seen := map[string]bool{}
	add := func(name string, created int64) {
		if !seen[name] {
			if _, gerr := s.rt.Resolve(id, name); gerr == nil {
				seen[name] = true
				data = append(data, model{ID: name, Object: "model", Created: created, OwnedBy: "gateway"})
			}
		}
	}
	add("default", 0)
	for _, a := range s.st.Aliases() {
		add(a.Alias, a.UpdatedAt/1000)
	}
	allowed := id.App.AllowedModels
	if id.Key.AllowedModels != nil {
		allowed = id.Key.AllowedModels
	}
	for _, m := range allowed {
		if !strings.HasSuffix(m, "/*") {
			add(m, 0)
		}
	}
	writeJSON(w, http.StatusOK, nil, map[string]any{"object": "list", "data": data})
}

// call is the per-request state that ends up in the UsageEvent.
type call struct {
	id      string
	started time.Time
	ident   *store.Identity
	user    *store.AppUser
	model   string
	stream  bool
	route   router.Route
	res     router.Result
	usage   *core.Usage
	status  int
	errCode string

	req      *core.Request // the upstream request, once parsed
	outChars int           // generated text and arguments streamed so far
}

// Rough token estimates for streams that end before the upstream reports
// usage. A cut-short request is still billed by the upstream, so it must
// never be recorded as free.
const (
	charsPerToken       = 4
	imageTokensEstimate = 1000
)

// meterPartial fills usage for a stream that ended early: what the adapter
// already knows (Anthropic's input count from message_start), and estimates
// for the rest.
func (c *call) meterPartial(st core.Stream) {
	var u core.Usage
	if c.usage != nil {
		u = *c.usage
	} else if p, ok := st.(core.PartialUsager); ok && st != nil {
		if pu := p.PartialUsage(); pu != nil {
			u = *pu
		}
	}
	if u.InputTokens == 0 {
		u.InputTokens = estimateInput(c.req)
	}
	u.OutputTokens = max(u.OutputTokens, (c.outChars+charsPerToken-1)/charsPerToken)
	c.usage = &u
}

func estimateInput(req *core.Request) int {
	if req == nil {
		return 0
	}
	chars, images := 0, 0
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			chars += len(p.Text)
			if p.Type == "image" {
				images++
			}
		}
		for _, tc := range m.ToolCalls {
			chars += len(tc.Name) + len(tc.Arguments)
		}
	}
	for _, t := range req.Tools {
		chars += len(t.Name) + len(t.Description) + len(t.Parameters)
	}
	if rf := req.ResponseFormat; rf != nil {
		chars += len(rf.Schema)
	}
	return (chars+charsPerToken-1)/charsPerToken + images*imageTokensEstimate
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request, kind string) {
	prefix := map[string]string{"chat": "chatcmpl-", "responses": "resp_", "embeddings": "emb-"}[kind]
	c := &call{id: prefix + randID(24), started: s.now(), status: http.StatusOK}
	w.Header().Set("X-Request-Id", c.id)
	// closing and wg.Add are checked together under mu, so Shutdown never
	// starts waiting while a request is between the two.
	s.mu.Lock()
	if s.closing.Load() {
		s.mu.Unlock()
		writeError(w, core.Errf(503, "server_shutting_down", "The gateway is restarting; retry shortly."))
		return
	}
	s.wg.Add(1)
	s.mu.Unlock()
	s.active.Add(1)
	defer func() { s.active.Add(-1); s.wg.Done() }()

	ident, err := s.authenticate(r)
	if err != nil {
		ge := asGateway(err)
		s.log.Info("request rejected", "id", c.id, "path", r.URL.Path, "status", ge.Status, "code", ge.Code, "ip", r.RemoteAddr)
		writeError(w, ge)
		return
	}
	c.ident = ident
	c.user = ident.User

	ctx, cancel := context.WithCancelCause(core.WithRequestID(r.Context(), c.id))
	defer cancel(nil)
	stop := context.AfterFunc(s.base, func() { cancel(errShutdown) })
	defer stop()
	ctx, cancelT := context.WithTimeoutCause(ctx, s.cfg.Timeout, errTimeout)
	defer cancelT()

	defer s.record(c)
	err = s.handle(ctx, w, r, kind, c)
	if err == nil {
		return
	}
	ge := s.classify(ctx, r, err)
	c.status, c.errCode = ge.Status, ge.Code
	if errors.Is(err, errWritten) {
		return
	}
	if ra := retryAfter(err); ra != "" {
		w.Header().Set("Retry-After", ra)
	}
	writeError(w, ge)
}

// errWritten wraps an error already reported to the client in-band.
var errWritten = errors.New("error already written")

type writtenErr struct{ err error }

func (e writtenErr) Error() string   { return e.err.Error() }
func (e writtenErr) Unwrap() []error { return []error{e.err, errWritten} }

// classify turns any failure into the GatewayError shown to the client.
func (s *Server) classify(ctx context.Context, r *http.Request, err error) *core.GatewayError {
	switch cause := context.Cause(ctx); {
	case errors.Is(cause, errTimeout):
		return core.Errf(504, "gateway_timeout", "The request exceeded the gateway timeout of %s.", s.cfg.Timeout)
	case errors.Is(cause, errShutdown):
		return core.Errf(503, "server_shutting_down", "The gateway is restarting; retry shortly.")
	case r.Context().Err() != nil, errors.Is(err, errClientGone):
		return &core.GatewayError{Status: 499, Type: "invalid_request_error", Code: "client_disconnected", Message: "The client disconnected."}
	}
	return asGateway(err)
}

func asGateway(err error) *core.GatewayError {
	var ge *core.GatewayError
	var ue *core.UpstreamError
	var ve *store.ValidationError
	switch {
	case errors.As(err, &ge):
		return ge
	case errors.As(err, &ue):
		return upstreamGateway(ue)
	case errors.As(err, &ve):
		e := core.Errf(ve.Status, ve.Code, "%s", ve.Message)
		e.Param = ve.Param
		return e
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return core.Errf(504, "gateway_timeout", "The request was cancelled before it completed.")
	}
	return core.Errf(500, "internal_error", "The gateway hit an internal error.")
}

func upstreamGateway(ue *core.UpstreamError) *core.GatewayError {
	status := ue.Status
	switch ue.Kind {
	case core.ErrClient:
		if status < 400 || status > 499 {
			status = 400
		}
	case core.ErrRateLimit, core.ErrExhausted:
		status = 429
	default:
		status = 502
		if ue.Code == "upstream_timeout" {
			status = 504
		}
	}
	e := core.Errf(status, ue.Code, "%s", ue.Message)
	if ue.Type != "" && ue.Kind == core.ErrClient {
		e.Type = ue.Type
	}
	if e.Code == "" {
		e.Code = "upstream_error"
	}
	e.Param = ue.Param
	return e
}

func retryAfter(err error) string {
	var he *httpError
	var ue *core.UpstreamError
	switch {
	case errors.As(err, &he):
		return he.retryAfter
	case errors.As(err, &ue) && ue.RetryAfter > 0 && (ue.Kind == core.ErrRateLimit || ue.Kind == core.ErrExhausted):
		return strconv.Itoa(int((ue.RetryAfter + time.Second - 1) / time.Second))
	}
	return ""
}

func (s *Server) handle(ctx context.Context, w http.ResponseWriter, r *http.Request, kind string, c *call) error {
	// RPM comes before the body is read, so a rate-limited key can't fill
	// memory; the body budget is reserved as bytes actually arrive.
	if err := s.checkRPM(c.ident); err != nil {
		return err
	}
	raw, release, err := s.readBody(ctx, w, r)
	if err != nil {
		return err
	}
	defer release()
	if kind == "embeddings" {
		return s.embeddings(ctx, w, raw, c) // the raw body is forwarded upstream
	}
	var meta *respMeta
	var respDropped []string
	if kind == "responses" {
		if raw, meta, respDropped, err = responsesToChat(raw); err != nil {
			return err
		}
	}
	// The body budget stays held until the request ends: the parsed request,
	// and its upstream translation, live as long as the call.
	in, err := parseChat(raw)
	if err != nil {
		return err
	}
	in.Req.Dropped = append(in.Req.Dropped, respDropped...)
	if meta != nil && meta.WebSearch != nil {
		in.Req.WebSearch = meta.WebSearch
		if meta.RequireTool {
			in.Req.ToolChoice = "required"
		}
	}
	c.model, c.stream = in.Model, in.Stream
	if err := s.attribute(r.Context(), c, in.User); err != nil {
		return err
	}
	ref := in.User
	if c.user != nil {
		ref = c.user.ID
	}
	if ref != "" {
		in.Req.User = c.ident.App.ID + ":" + ref
	}
	in.Req.PromptCacheKey = promptCacheKey(c.ident, in.CacheKey)
	route, gerr := s.rt.Resolve(c.ident, in.Model)
	if gerr != nil {
		return gerr
	}
	c.route = route
	if route.Kind != router.KindChat {
		return badRequest("invalid_model", "model", "The model `%s` is an embedding model; use /v1/embeddings.", in.Model)
	}
	if err := s.gates(ctx, c); err != nil {
		return err
	}
	defer s.sem.release()
	releaseImages, err := in.loadImages(ctx, s.Images, s.bodies)
	defer releaseImages()
	if err != nil {
		return err
	}

	model := route.Alias
	if in.Model != "default" && in.Model != "" {
		model = in.Model
	}
	created := s.now().Unix()
	h := http.Header{}
	var sk sink
	if meta != nil {
		sk = &respSink{id: c.id, created: created, model: model, meta: meta, stream: in.Stream, headers: h, w: w,
			nextID: func(p string) string { return p + randID(24) }}
	} else {
		sk = &chatSink{head: chatHead{ID: c.id, Object: "chat.completion.chunk", Created: created, Model: model, SystemFingerprint: "sluice"},
			stream: in.Stream, includeUsage: in.IncludeUsage, headers: h, w: w}
	}

	c.req = in.Req
	st, res, started, err := s.open(ctx, route, in.Req, sk)
	c.res = res
	if err != nil {
		if res.Attempts > 0 && ctx.Err() != nil {
			// The client left (or the deadline hit) while an upstream attempt
			// was running, e.g. a model still thinking. The upstream bills
			// that attempt, so it must not be recorded as free.
			c.meterPartial(nil)
		}
		if started && sk.fail(s.classify(ctx, r, err)) {
			return writtenErr{err}
		}
		return err
	}
	defer st.Close()
	// Too late for these if the stream had to start before Open returned.
	h.Set("X-Gateway-Upstream", res.Target.Provider)
	if len(in.Req.Dropped) > 0 {
		h.Set("X-Gateway-Dropped-Params", strings.Join(dedupe(in.Req.Dropped), ","))
	}
	return s.pump(ctx, r, st, sk, c, started)
}

// open runs the router's Open. For a streaming client it doesn't wait in
// silence: Open can take minutes while a model thinks, so after one ping
// interval it starts the SSE response and pings until Open returns (an
// error after that is reported in-band). started reports whether it did.
func (s *Server) open(ctx context.Context, route router.Route, req *core.Request, sk sink) (core.Stream, router.Result, bool, error) {
	if !sk.streaming() {
		st, res, err := s.rt.Open(ctx, route, req)
		return st, res, false, err
	}
	type opened struct {
		st  core.Stream
		res router.Result
		err error
	}
	ch := make(chan opened, 1)
	go func() {
		// A panic in an adapter must fail this request, not the process.
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic opening upstream", "id", core.RequestID(ctx), "panic", v, "stack", string(debug.Stack()))
				ch <- opened{err: fmt.Errorf("upstream open panicked: %v", v)}
			}
		}()
		st, res, err := s.rt.Open(ctx, route, req)
		ch <- opened{st, res, err}
	}()
	tick := time.NewTicker(s.ping)
	defer tick.Stop()
	started, writable := false, true
	for {
		select {
		case o := <-ch:
			return o.st, o.res, started, o.err
		case <-tick.C:
			if !writable {
				continue // client gone; ctx ends soon and Open returns
			}
			var err error
			if !started {
				started, err = true, sk.start()
			} else {
				err = sk.ping()
			}
			writable = err == nil
		}
	}
}

// gates applies budgets and then the concurrency queue (RPM was checked
// before the body was read). On success the caller must release the semaphore.
func (s *Server) gates(ctx context.Context, c *call) error {
	id := *c.ident
	id.User = c.user
	if err := s.checkBudgets(ctx, &id); err != nil {
		return err
	}
	return s.sem.acquire(ctx)
}

// attribute binds the client's `user` to an app user. An unknown user on a
// service key stays unattributed (clients often send opaque ids), but a
// user-bound key may only name its own user, and inactive users are refused.
func (s *Server) attribute(ctx context.Context, c *call, ref string) error {
	if ref == "" {
		return nil
	}
	u, err := s.st.FindAppUser(ctx, c.ident.App.ID, ref)
	if err != nil {
		return err
	}
	if u == nil && c.user == nil {
		return nil
	}
	if u == nil || !u.Active || (c.user != nil && c.user.ID != u.ID) {
		e := core.Errf(403, "user_not_allowed", "The user does not match an active user authorized for this key.")
		e.Param = "user"
		return e
	}
	c.user = u
	return nil
}

type item struct {
	ev  core.Event
	err error
}

// pump copies events from st to sk, pinging idle streams. It returns nil
// once the response is complete.
func (s *Server) pump(ctx context.Context, r *http.Request, st core.Stream, sk sink, c *call, started bool) (err error) {
	defer func() {
		if err != nil {
			c.meterPartial(st)
		}
	}()
	events := make(chan item)
	done := make(chan struct{})
	defer close(done)
	go func() {
		defer func() {
			if v := recover(); v != nil {
				s.log.Error("panic reading upstream stream", "id", core.RequestID(ctx), "panic", v, "stack", string(debug.Stack()))
				select {
				case events <- item{err: fmt.Errorf("upstream stream panicked: %v", v)}:
				case <-done:
				}
			}
		}()
		for {
			ev, err := st.Next()
			select {
			case events <- item{ev, err}:
			case <-done:
				return
			}
			if err != nil {
				return
			}
		}
	}()
	fail := func(err error) error {
		ge := s.classify(ctx, r, err)
		if sk.fail(ge) {
			return writtenErr{err}
		}
		return err
	}
	gone := func(err error) error {
		if err == nil {
			return nil
		}
		return writtenErr{fmt.Errorf("%w: %v", errClientGone, err)}
	}
	if !started {
		if err := sk.start(); err != nil {
			return gone(err)
		}
	}
	var ping *time.Ticker
	var pingC <-chan time.Time
	if sk.streaming() {
		ping = time.NewTicker(s.ping)
		defer ping.Stop()
		pingC = ping.C
	}
	finish := ""
	for {
		select {
		case <-ctx.Done():
			st.Close()
			return fail(ctx.Err())
		case <-pingC:
			if err := sk.ping(); err != nil {
				return gone(err)
			}
		case it := <-events:
			if it.err != nil {
				if !errors.Is(it.err, io.EOF) {
					return fail(it.err)
				}
				if finish == "" {
					return fail(&core.UpstreamError{Kind: core.ErrUnavailable, Status: 502, Code: "upstream_incomplete",
						Message: "The upstream stream ended before the response finished."})
				}
				return gone(sk.end(finish, c.usage))
			}
			switch it.ev.Type {
			case core.EvText, core.EvRefusal, core.EvToolArgs, core.EvReasoning:
				c.outChars += len(it.ev.Text)
			case core.EvUsage:
				if it.ev.Usage != nil {
					u := *it.ev.Usage
					c.usage = &u
				}
			case core.EvFinish:
				finish = it.ev.FinishReason
			}
			if err := sk.event(it.ev); err != nil {
				return gone(err)
			}
			if ping != nil {
				ping.Reset(s.ping)
			}
		}
	}
}

func (s *Server) embeddings(ctx context.Context, w http.ResponseWriter, raw []byte, c *call) error {
	var b struct {
		Model *string         `json:"model"`
		Input json.RawMessage `json:"input"`
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return decodeErr(err, "")
	}
	if b.Model == nil || *b.Model == "" {
		return badRequest("missing_required_parameter", "model", "You must provide a model parameter.")
	}
	if isNull(b.Input) {
		return badRequest("missing_required_parameter", "input", "You must provide an input parameter.")
	}
	c.model = *b.Model
	route, gerr := s.rt.Resolve(c.ident, *b.Model)
	if gerr != nil {
		return gerr
	}
	c.route = route
	if route.Kind != router.KindEmbedding {
		return badRequest("invalid_model", "model", "The model `%s` is not an embedding model.", *b.Model)
	}
	if err := s.gates(ctx, c); err != nil {
		return err
	}
	defer s.sem.release()
	body, usage, res, err := s.rt.Embed(ctx, route, raw)
	c.res = res
	if err != nil {
		return err
	}
	c.usage = &usage
	var out map[string]json.RawMessage
	if json.Unmarshal(body, &out) == nil && out != nil {
		out["model"], _ = json.Marshal(route.Alias)
		body, _ = json.Marshal(out)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Gateway-Upstream", res.Target.Provider)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	return nil
}

// record writes the request's single UsageEvent.
func (s *Server) record(c *call) {
	e := store.UsageEvent{
		ID: c.id, AppID: c.ident.App.ID, Model: c.model, Provider: c.res.Target.Provider, UpstreamModel: c.res.Target.Model,
		AccountID: c.res.AccountID, Attempts: c.res.Attempts, Status: c.status, ErrorCode: c.errCode,
		StartedAt: c.started.UnixMilli(), DurationMS: s.now().Sub(c.started).Milliseconds(), Stream: c.stream,
	}
	if c.route.Alias != "" {
		e.Model = c.route.Alias
	}
	if c.user != nil {
		e.UserID = &c.user.ID
	}
	e.KeyID = &c.ident.Key.ID
	if u := c.usage; u != nil {
		in, out, cached, cw, rs, tot := u.InputTokens, u.OutputTokens, u.CachedTokens, u.CacheWriteTokens, u.ReasoningTokens, u.Total()
		e.InputTokens, e.OutputTokens, e.CachedTokens, e.CacheWriteTokens, e.ReasoningTokens, e.TotalTokens = &in, &out, &cached, &cw, &rs, &tot
		if u.WebSearches > 0 {
			ws := u.WebSearches
			e.WebSearches = &ws
		}
		if e.UpstreamModel != "" {
			cost := pricing.CostOf(s.st, e.UpstreamModel, *u, s.log)
			e.CostMicros = &cost
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.st.RecordUsage(ctx, e); err != nil {
		s.log.Error("record usage", "id", c.id, "err", err)
	}
	// One access line per authenticated request; never prompts or secrets.
	attrs := []any{"id", c.id, "app", e.AppID, "key", c.ident.Key.ID, "model", e.Model, "upstream", e.UpstreamModel,
		"account", e.AccountID, "attempts", e.Attempts, "status", e.Status, "duration_ms", e.DurationMS, "stream", e.Stream}
	if e.UserID != nil {
		attrs = append(attrs, "user", *e.UserID)
	}
	if e.ErrorCode != "" {
		attrs = append(attrs, "error", e.ErrorCode)
	}
	if e.TotalTokens != nil {
		attrs = append(attrs, "tokens", *e.TotalTokens)
	}
	if e.CostMicros != nil {
		attrs = append(attrs, "cost_micros", *e.CostMicros)
	}
	s.log.Info("request", attrs...)
}

// readBody reads the JSON body, reserving the in-flight byte budget one
// chunk at a time as bytes arrive, so a client that declares a large body and
// then drips it holds only what it has sent. The returned release is
// idempotent and must be called.
func (s *Server) readBody(ctx context.Context, w http.ResponseWriter, r *http.Request) ([]byte, func(), error) {
	noop := func() {}
	if mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mt != "application/json" {
		return nil, noop, core.Errf(415, "unsupported_media_type", "Send the request body as application/json.")
	}
	if r.ContentLength > maxBodyBytes {
		return nil, noop, core.Errf(413, "request_too_large", "The request body exceeds 64 MiB.")
	}
	var held []func()
	var once sync.Once
	release := func() {
		once.Do(func() {
			for _, f := range held {
				f()
			}
		})
	}
	// Bound slow uploads separately from the request timeout; the deadline is
	// lifted afterwards so disconnect detection keeps working while we stream.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Now().Add(min(s.cfg.Timeout, bodyReadTimeout)))
	defer rc.SetReadDeadline(time.Time{})
	body := http.MaxBytesReader(w, r.Body, maxBodyBytes)
	var buf bytes.Buffer
	var reserved int64
	for {
		if int64(buf.Len()) == reserved {
			rel, err := s.bodies.acquire(ctx, bodyChunk)
			if err != nil {
				release()
				return nil, noop, err
			}
			held = append(held, rel)
			reserved += bodyChunk
		}
		_, err := io.CopyN(&buf, body, reserved-int64(buf.Len()))
		if err == io.EOF {
			return buf.Bytes(), release, nil
		}
		var mbe *http.MaxBytesError
		switch {
		case errors.As(err, &mbe):
			release()
			return nil, noop, core.Errf(413, "request_too_large", "The request body exceeds 64 MiB.")
		case err != nil:
			release()
			return nil, noop, core.Errf(408, "request_timeout", "The request body could not be read.")
		}
	}
}

func writeJSON(w http.ResponseWriter, status int, extra http.Header, v any) {
	h := w.Header()
	for k, vs := range extra {
		h[k] = vs
	}
	h.Set("Content-Type", "application/json")
	b, err := json.Marshal(v)
	if err != nil {
		status, b = 500, []byte(`{"error":{"message":"encoding failed","type":"api_error","param":null,"code":"internal_error"}}`)
	}
	w.WriteHeader(status)
	_, _ = w.Write(append(b, '\n'))
}

func writeError(w http.ResponseWriter, e *core.GatewayError) {
	status := e.Status
	if status == 0 {
		status = 500
	}
	writeJSON(w, status, nil, errorBody(e))
}

func dedupe(xs []string) []string {
	seen := map[string]bool{}
	out := xs[:0:0]
	for _, x := range xs {
		if !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

const base62 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

func randID(n int) string {
	b := make([]byte, n)
	m := big.NewInt(int64(len(base62)))
	for i := range b {
		k, _ := rand.Int(rand.Reader, m)
		b[i] = base62[k.Int64()]
	}
	return string(b)
}

// promptCacheKey is the OpenAI prompt_cache_key sent upstream. Requests sharing
// a prefix land on the same cache when they share a key, so by default every
// request on one API key shares one; a client's own prompt_cache_key splits it
// further. It is hashed and namespaced per app, so apps never share a cache key
// and the client's value never reaches the provider as written.
func promptCacheKey(id *store.Identity, client string) string {
	scope := "key:" + id.Key.ID
	if client != "" {
		scope = "client:" + client
	}
	sum := sha256.Sum256([]byte(id.App.ID + "\x00" + scope))
	return "gw-" + hex.EncodeToString(sum[:16])
}
