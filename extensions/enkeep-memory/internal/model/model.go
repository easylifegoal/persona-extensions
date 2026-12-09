// Package model is how the curator asks a language model for a judgement, and what it may spend doing so.
//
// Every call is one turn with a JSON answer: no agents, no tools, no files. The model never sees more than the
// lines the triage admitted, and what it answers is checked by the verify package before anything is kept.
package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/sdk/go/ext"
	"github.com/nwverse/persona/sdk/go/wire"
)

// Tier is the class of model a step asks for; the hub maps it to the user's own model settings.
type Tier string

const (
	Small  Tier = "small"  // Haiku class: daily digests, triage tags
	Medium Tier = "medium" // Sonnet class: weekly consolidation
)

// Request is one call.
type Request struct {
	Step      string          // triage | daily | weekly: also the usage purpose
	Tier      Tier            //
	System    string          //
	User      string          // the input, usually JSON
	MaxTokens int             //
	Schema    json.RawMessage // the JSON schema of the answer
	Timeout   int             // seconds for the whole call; 0: by tier (callTimeout)
	// Models, when set, is the call's own chain of candidates in place of the route's (the primary models and the
	// size's fallback): the periodic overview asks for named models only (internal/overview). A hub without
	// "models" still runs the call on the purpose's model, as for every routed call.
	Models []string
	// Effort is an optional reasoning-effort hint ("low"|"medium"|"high") for calls that opt into it
	// (the History Lane's dedicated SSD chain). The current model.complete wire
	// (wire.ModelCompleteParams in the copied SDK) has no per-call effort field, so Hub.params
	// does not send it today; the value is carried on the Request for logging, validation and
	// future wire support, and hub-side model-channel effort wiring applies the configured
	// effort per channel. It never changes the wire protocol or breaks older hubs.
	Effort string
}

// Response is a call's answer and what it cost.
type Response struct {
	Text      string
	Model     string
	InTokens  int
	OutTokens int
	// Nonconforming is the hub's account of how Text fails the request's schema, when it returned the reply anyway
	// (invalid_output): the caller's own checks of each item decide what is kept.
	Nonconforming string
}

// Model answers requests.
type Model interface {
	Complete(ctx context.Context, r Request) (Response, error)
}

// ErrUnavailable: the hub cannot run a model for the extension now: a hub without model.complete (older than
// nwverse/persona#6102), the permission not granted, nothing set up for the extension's purpose, or the connection
// held for quota or load past the call's wait (a *PausedError, which is ErrPaused as well). The curator then runs
// only its deterministic steps; the wrapped message says which.
var ErrUnavailable = errors.New("model unavailable to extensions")

// ErrRefused: the model declined this input (the Messages API's stop_reason "refusal", a safety classifier). The
// hub sends that as model_failed with its message "the model declined to answer", and the same input is declined
// again: the curator does not resend it as it is but splits it into smaller batches (curate's inBatches).
var ErrRefused = errors.New("model declined to answer")

// ErrUnreadableOutput: the model returned an empty, truncated, or non-JSON reply that cannot be parsed into the
// step's expected output structure. Like ErrRefused, batch steps split and retry rather than marking the batch done
// or treating the model as unavailable.
var ErrUnreadableOutput = errors.New("model reply was unreadable")

// refused says whether a model_failed error is a refusal. The hub has no code of its own for it, only the message
// of its ErrRefused ("ai: the model declined to answer"); the other words are other upstreams' refusals. Not
// "refused": "connection refused" is a network failure, worth retrying as it is.
func refused(msg string) bool {
	m := strings.ToLower(msg)
	// "rejected as invalid": an OpenAI-style upstream turning a request down for what it contains, with a 400 and no
	// reply (seen with a GPT model on a group chat); like a refusal, a smaller part may go through.
	for _, w := range []string{"declined to answer", "refusal", "content_filter", "rejected as invalid"} {
		if strings.Contains(m, w) {
			return true
		}
	}
	return false
}

// Hub calls model.complete on the hub (nwverse/persona#6102, permission "models"). The hub runs it on the
// extension's own purpose extension.<id> in Settings › Model configuration, which follows the knowledge base's model
// until the user picks another; the extension never holds a key. With a Route, each call hands the hub its chain of
// candidate models (model.complete's "models"), which the hub tries in order; without one, or on a hub that does not
// take "models", the call runs on the purpose's model. There is no budget and no cap: each call's usage
// comes back and is recorded per day and step (Metered).
type Hub struct {
	H         *ext.Hub
	Extension string
	Route     *Route    // nil, or without models: every call on the purpose's model, as before 0.2.0-beta.30
	RouteRef  *RouteRef // optional atomic route holder; when non-nil, read once per call instead of Route
	// PauseBudget is how long one call waits in all for the hub's holds (model_paused, pause.go); 0:
	// PauseBudgetDefault.
	PauseBudget time.Duration
	// Logf logs the waits; nil: the route's.
	Logf func(format string, args ...any)
	// Limit is the turn every call waits for (limit.go); nil: the process's shared limiter for calls to the hub, none
	// for a test's own call.
	Limit *Limiter
	// TestCall overrides H.Call("model.complete", ...) for cross-package offline tests only; production code must leave it nil.
	TestCall func(ctx context.Context, params, out any) error
	// call makes one model.complete and decodes its result into out (tests replace it); nil: H.Call.
	call func(ctx context.Context, params, out any) error
	// now and sleep are the clock and the wait (tests replace them); nil: time.Now, a timer that ends with ctx.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
}

// callTimeout bounds one call, the hub's second try for a reply that does not match the schema included.
func callTimeout(t Tier) int {
	if t == Medium {
		return 600
	}
	return 300
}

func (h Hub) params(r Request) wire.ModelCompleteParams {
	return wire.ModelCompleteParams{
		System: r.System, Messages: []wire.ModelMessage{{Role: wire.ModelRoleUser, Content: r.User}},
		MaxTokens: r.MaxTokens, JSONSchema: r.Schema, TimeoutSeconds: timeout(r), Label: r.Step,
	}
}

func timeout(r Request) int {
	if r.Timeout > 0 {
		return r.Timeout
	}
	return callTimeout(r.Tier)
}

func (h Hub) do(ctx context.Context, params, out any) error {
	if h.TestCall != nil {
		return h.TestCall(ctx, params, out)
	}
	if h.call != nil {
		return h.call(ctx, params, out)
	}
	return h.H.Call(ctx, "model.complete", params, out)
}

// Complete asks for one answer. A call the hub holds (model_paused) waits until the hold lets go and is asked again,
// within PauseBudget (pause.go); past it the error is a *PausedError.
func (h Hub) Complete(ctx context.Context, r Request) (Response, error) {
	return h.waitHeld(ctx, r, h.once)
}

// RecordMissingRaw records n forced-rerun Done chunks whose raw answer was missing on disk
// and had to be re-sent to the model, so the count appears in model-routes.json and CostLines.
func (h Hub) RecordMissingRaw(n int) {
	if n <= 0 {
		return
	}
	if rt := h.activeRoute(); rt != nil && rt.Stats != nil {
		rt.Stats.RecordMissingRaw(rt.now(), n)
	}
}

func (h Hub) activeRoute() *Route {
	if h.RouteRef != nil {
		return h.RouteRef.Get()
	}
	return h.Route
}

func (h Hub) once(ctx context.Context, r Request) (Response, error) {
	if l := h.limiter(); l != nil {
		release, err := l.Acquire(ctx)
		if err != nil {
			return Response{}, err
		}
		defer release()
	}
	rt := h.activeRoute()
	if rt != nil && (rt.Enabled() || len(r.Models) > 0) {
		return rt.complete(ctx, r, h.chained, h.legacy)
	}
	if rt == nil && len(r.Models) > 0 {
		// A call carrying its own candidate chain (for example the History Lane's
		// dedicated model) without a configured route must still send "models"
		// through model.complete instead of falling into the legacy purpose-model
		// path and silently dropping the override. A transient zero Route supplies
		// the chain machinery; r.Models replaces its empty chain inside complete.
		rt := &Route{}
		return rt.complete(ctx, r, h.chained, h.legacy)
	}
	return h.legacy(ctx, r)
}

func (h Hub) limiter() *Limiter {
	if h.Limit != nil {
		return h.Limit
	}
	if h.call == nil && h.TestCall == nil {
		return shared
	}
	return nil
}

// legacy is the call on the purpose's model, as before routes.
func (h Hub) legacy(ctx context.Context, r Request) (Response, error) {
	var out wire.ModelCompleteResult
	err := h.do(ctx, h.params(r), &out)
	var e *ext.Error
	if errors.As(err, &e) {
		if p, ok := pausedOf(e.Code, e.Message, e.Data, h.clock()); ok { // held: waited out by Complete
			return Response{}, p
		}
		switch e.Code {
		case wire.ErrorCodeUnknownMethod, wire.ErrorCodeUnsupported, wire.ErrorCodePermissionDenied,
			wire.ModelErrorCodeModelUnavailable, wire.ModelErrorCodeAssistantOffline:
			return Response{}, fmt.Errorf("%w: %s", ErrUnavailable, e.Message)
		case wire.ModelErrorCodeModelRefused: // a hub that names a refusal with its own code
			return Response{}, &RefusalError{Message: e.Message, Models: []string{"purpose"}}
		case wire.ModelErrorCodeModelFailed:
			if refused(e.Message) {
				return Response{}, &RefusalError{Message: e.Message, Models: []string{"purpose"}}
			}
		case wire.ModelErrorCodeInvalidOutput:
			// The reply did not match the schema after the hub's second try (a model that leaves a field out, say).
			// The curator checks every item of an answer on its own: take the reply when it is still a valid JSON
			// object and let those checks keep what holds; empty, truncated, or non-JSON replies are unreadable.
			if r, ok := fromInvalidOutput(e.Data); ok {
				return r, nil
			}
			return Response{}, &UnreadableOutputError{Message: e.Message, Models: []string{"purpose"}}
		}
	}
	if err != nil {
		return Response{}, err
	}
	if out.StopReason == "refusal" { // a hub that passes the upstream's stop reason through
		return Response{}, &RefusalError{Message: "stop_reason refusal", Models: []string{cmpOr(out.Model, "purpose")}}
	}
	return response(r, out), nil
}

func response(r Request, out wire.ModelCompleteResult) Response {
	text := out.Text
	if len(r.Schema) > 0 && len(out.JSON) > 0 { // the hub checked it against the schema: take the decoded value
		text = string(out.JSON)
	}
	u := out.Usage
	return Response{Text: text, Model: out.Model, InTokens: u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutTokens: u.OutputTokens}
}

// chained makes model.complete with the route's candidates (persona #10398).
func (h Hub) chained(ctx context.Context, r Request, models []string) (chainResult, error) {
	var out chainResult
	err := h.do(ctx, chainParams{ModelCompleteParams: h.params(r), Models: models}, &out)
	return out, err
}

// Usage is what the calls cost in tokens, recorded per day and step for the report (there is no cap: the user
// asked for none; the hub's own usage records are what is billed).
type Usage interface {
	Record(day, step string, in, out int)
}

// Metered wraps a model and records its usage.
type Metered struct {
	Model Model
	Usage Usage
	Day   string
	Calls int
	mu    sync.Mutex
}

func (m *Metered) Complete(ctx context.Context, r Request) (Response, error) {
	resp, err := m.Model.Complete(ctx, r)
	if err != nil {
		return resp, err
	}
	m.mu.Lock()
	m.Calls++
	if m.Usage != nil {
		m.Usage.Record(m.Day, r.Step, resp.InTokens, resp.OutTokens)
	}
	m.mu.Unlock()
	return resp, nil
}

// CallsCount returns the number of completed model calls recorded by m, safe for concurrent callers.
func (m *Metered) CallsCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Calls
}

// fromInvalidOutput is the reply an invalid_output error carries (wire.ModelInvalidOutput), only when
// the text is a complete, valid JSON object (e.g. missing or extra schema fields, not empty/truncated prose).
// Markdown-fenced JSON (```json ... ```) is also rejected here because the hub already decodes valid
// JSON replies into ModelCompleteResult.JSON before falling back to invalid_output.
func fromInvalidOutput(data json.RawMessage) (Response, bool) {
	var bad wire.ModelInvalidOutput
	if json.Unmarshal(data, &bad) != nil {
		return Response{}, false
	}
	trimmed := strings.TrimSpace(bad.Text)
	if trimmed == "" || trimmed[0] != '{' || !json.Valid([]byte(trimmed)) {
		return Response{}, false
	}
	u := bad.Usage
	return Response{Text: bad.Text, InTokens: u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutTokens: u.OutputTokens, Nonconforming: bad.Problem}, true
}
