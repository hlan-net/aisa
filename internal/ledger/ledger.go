package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/hlan-net/aisa/internal/metrics"
	"github.com/hlan-net/aisa/internal/pricing"
	"github.com/hlan-net/aisa/internal/quotas"
)

// maxBody bounds the request body aisa reads for usage events (16 MiB).
const maxBody = 16 << 20

// maxLabel bounds the length of string labels (request_id, consumer, model, backend) to prevent oversized metric labels.
const maxLabel = 256

// Charger counts the tokens of a consumer towards its quota; quotas.Quota implements it. It
// logs and counts its own errors.
type Charger interface {
	Charge(ctx context.Context, consumer string, tokens int64, at time.Time) error
}

// Pricer looks up the price of a model; pricing.Prices implements it.
type Pricer interface {
	Lookup(model string) (pricing.Price, bool)
}

// Handler ingests usage events from gateways at POST /v1/usage.
type Handler struct {
	metrics   *metrics.Metrics
	dedup     *Dedup
	charger   Charger
	budget    Charger
	group     Charger
	groupOf   func(consumer string) string
	provider  ProviderCharger
	pricer    Pricer
	estimator *Estimator
	log       *slog.Logger
	now       func() time.Time
}

// Options set how the handler accounts usage.
type Options struct {
	// EstimateDefaultTokens is charged for a successful request whose event has no token
	// counts when nothing is known yet of its consumer and model (AISA_LEDGER_ESTIMATE_DEFAULT_TOKENS).
	// Zero charges nothing in that case.
	EstimateDefaultTokens int64
	// Pricer looks up model prices for aisa_cost_total, and says which models the budgets
	// bound. When nil, cost is not computed and nothing is charged to the budgets.
	Pricer Pricer
	// Budget counts the tokens used on priced models towards the consumer's monthly budget;
	// budgets.Monthly implements it. When nil, budgets are not charged.
	Budget Charger
	// Group counts the tokens used on priced models towards the monthly budget of the group
	// GroupOf names for the consumer when the event arrives; budgets.Monthly implements it.
	// When either is nil, group budgets are not charged.
	Group Charger
	// GroupOf names the group a consumer is in now, "" for none. It also puts the consumer's
	// tokens and cost into aisa_group_tokens_total and aisa_group_cost_total. Nil: no groups.
	GroupOf func(consumer string) string
	// Provider counts every request's tokens towards the budget of the provider key that
	// served it; budgets.Ceiling implements it. When nil, provider budgets are not charged.
	Provider ProviderCharger
}

// ProviderCharger counts the tokens of a request to a model, answered by a backend, towards
// the budget of the backend's provider key.
type ProviderCharger interface {
	Charge(ctx context.Context, model, backend string, tokens int64, at time.Time) error
}

// New returns a usage handler. With a nil charger, tokens are not counted towards quotas.
func New(m *metrics.Metrics, dedup *Dedup, charger Charger, log *slog.Logger, opts Options) *Handler {
	return &Handler{
		metrics:   m,
		dedup:     dedup,
		charger:   charger,
		budget:    opts.Budget,
		group:     opts.Group,
		groupOf:   opts.GroupOf,
		provider:  opts.Provider,
		pricer:    opts.Pricer,
		estimator: NewEstimator(opts.EstimateDefaultTokens),
		log:       log,
		now:       time.Now,
	}
}

// chargeTimeout bounds the charges of one batch together, so a Redis that is down cannot keep
// a request busy for one timeout per consumer and minute.
const chargeTimeout = 5 * time.Second

// charge is the tokens of one consumer in one minute of a batch, charged together.
type charge struct {
	consumer string
	minute   time.Time
}

// providerCharge is the tokens of one model and backend in one minute of a batch.
type providerCharge struct {
	model, backend string
	minute         time.Time
}

// ServeHTTP answers POST /v1/usage.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	events, ok := h.readEvents(w, r)
	if !ok {
		return
	}

	b := batch{
		charges:         map[charge]int64{},
		budgetCharges:   map[charge]int64{},
		groupCharges:    map[charge]int64{},
		providerCharges: map[providerCharge]int64{},
		firstIndex:      -1,
	}
	for i, p := range events {
		h.take(&b, i, p)
	}
	h.chargeAll(r.Context(), h.charger, b.charges, "quota")
	h.chargeAll(r.Context(), h.budget, b.budgetCharges, "budget")
	h.chargeAll(r.Context(), h.group, b.groupCharges, "group budget")
	h.chargeProviders(r.Context(), b.providerCharges)

	if b.rejected > 0 {
		// One line per request, not per event: a sink with a systematic mistake sends every event
		// of every batch wrong, up to 10 000 per request.
		h.log.Warn("invalid usage events skipped",
			"rejected", b.rejected, "events", len(events), "first_index", b.firstIndex, "first_error", b.firstErr)
	}
	writeJSON(w, http.StatusOK, map[string]int{"accepted": b.accepted, "rejected": b.rejected})
}

// readEvents reads the events of a usage request. It answers a request that is not a POST, or
// whose body cannot be read or parsed, itself, and returns false.
func (h *Handler) readEvents(w http.ResponseWriter, r *http.Request) ([]Parsed, bool) {
	if r.Method != http.MethodPost {
		// Not counted: a log sink always POSTs, so this is a stray request (a probe, a scanner),
		// not usage that is being lost.
		w.Header().Set("Allow", http.MethodPost)
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed: want POST"})
		return nil, false
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			h.log.Warn("usage request rejected: body too large", "limit_bytes", maxBody)
			h.rejectRequest(w, http.StatusRequestEntityTooLarge, metrics.UsageRequestTooLarge, "request body too large")
			return nil, false
		}
		h.log.Warn("usage request rejected: unreadable body", "error", err)
		h.rejectRequest(w, http.StatusBadRequest, metrics.UsageRequestUnreadable, err.Error())
		return nil, false
	}

	events, err := ParseEvents(body)
	if err != nil {
		h.log.Warn("usage request rejected: malformed events", "error", err)
		h.rejectRequest(w, http.StatusBadRequest, metrics.UsageRequestMalformed, err.Error())
		return nil, false
	}
	return events, true
}

// batch is what one usage request adds up to: the events taken and refused, and the tokens
// to charge once the whole request has been read.
type batch struct {
	accepted, rejected int
	// firstErr and firstIndex are the first event refused, for the request's one log line.
	firstErr   error
	firstIndex int
	// charges are the tokens for the quotas, by consumer and minute.
	charges map[charge]int64
	// budgetCharges are those of priced models: the budgets bound the use of priced models
	// only, so their tokens are charged to both.
	budgetCharges map[charge]int64
	// groupCharges are those of budgetCharges by the consumer's group instead, for the group
	// budgets.
	groupCharges map[charge]int64
	// providerCharges count every request through a key, by the model and the backend that
	// answered; a fail-open request, without a consumer, went through a key too.
	providerCharges map[providerCharge]int64
}

// take adds the event at index i to the batch: refused when it is not valid, skipped when its
// request has been seen, and recorded and charged otherwise.
func (h *Handler) take(b *batch, i int, p Parsed) {
	ev := p.Event
	err := p.Err
	if err == nil {
		err = validateEvent(ev)
	}
	if err != nil {
		h.metrics.UsageEvents.WithLabelValues(metrics.EventRejected).Inc()
		if b.firstErr == nil {
			b.firstErr, b.firstIndex = err, i
		}
		b.rejected++
		return
	}
	b.accepted++
	if h.dedup.SeenOrAdd(ev.RequestID) {
		h.metrics.UsageEvents.WithLabelValues(metrics.EventDuplicate).Inc()
		h.log.Debug("duplicate usage event skipped", "request_id", ev.RequestID)
		return
	}

	h.metrics.UsageEvents.WithLabelValues(metrics.EventAccepted).Inc()
	// The group the consumer is in now, read once for the metrics and the group budget.
	group := h.groupOfConsumer(ev.Consumer)
	tokens := h.recordEvent(ev, group)
	if tokens <= 0 {
		return
	}
	minute := h.eventTime(ev).UTC().Truncate(time.Minute)
	if ev.Consumer != "" {
		key := charge{ev.Consumer, minute}
		b.charges[key] = quotas.AddTokens(b.charges[key], tokens)
		if h.paid(ev.Model) {
			b.budgetCharges[key] = quotas.AddTokens(b.budgetCharges[key], tokens)
			if group != "" && h.group != nil {
				gk := charge{group, minute}
				b.groupCharges[gk] = quotas.AddTokens(b.groupCharges[gk], tokens)
			}
		}
	}
	if h.provider != nil {
		key := providerCharge{ev.Model, ev.Backend, minute}
		b.providerCharges[key] = quotas.AddTokens(b.providerCharges[key], tokens)
	}
}

// eventTime is when the gateway logged the event, or now when its ts is missing, unreadable
// or in the future. Future times are taken as now here, before the charges are grouped, so they
// cannot split one consumer's charges into many minutes.
func (h *Handler) eventTime(ev Event) time.Time {
	now := h.now()
	if t, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(ev.Timestamp)); err == nil && !t.After(now) {
		return t
	}
	return now
}

// groupOfConsumer is the group a consumer is in now, "" when it is in none, the event names no
// consumer, or aisa knows no groups.
func (h *Handler) groupOfConsumer(consumer string) string {
	if h.groupOf == nil || consumer == "" {
		return ""
	}
	return h.groupOf(consumer)
}

// chargeProviders counts the tokens of a batch towards the provider budgets, as chargeAll does
// towards the quotas.
func (h *Handler) chargeProviders(ctx context.Context, charges map[providerCharge]int64) {
	if h.provider == nil || len(charges) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), chargeTimeout)
	defer cancel()
	done := 0
	for c, tokens := range charges {
		if ctx.Err() != nil {
			h.log.Warn("provider budget charges of a batch timed out; the rest are not counted",
				"charged", done, "skipped", len(charges)-done)
			return
		}
		_ = h.provider.Charge(ctx, c.model, c.backend, tokens, c.minute)
		done++
	}
}

// paid reports whether the budgets bound the use of a model: it has a price above zero.
func (h *Handler) paid(model string) bool {
	if h.pricer == nil {
		return false
	}
	price, ok := h.pricer.Lookup(model)
	return ok && price.Paid()
}

// chargeAll counts the tokens of a batch towards the quotas, or the budgets, with charger. It
// is not cancelled when the log sink goes away: the events are accepted, so their tokens count.
func (h *Handler) chargeAll(ctx context.Context, charger Charger, charges map[charge]int64, what string) {
	if charger == nil || len(charges) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), chargeTimeout)
	defer cancel()
	done := 0
	for c, tokens := range charges {
		if ctx.Err() != nil {
			h.log.Warn(what+" charges of a batch timed out; the rest are not counted",
				"charged", done, "skipped", len(charges)-done)
			return
		}
		// The charger logs and counts its errors; the events stay accepted, since a retry
		// would be dropped as a duplicate anyway.
		_ = charger.Charge(ctx, c.consumer, tokens, c.minute)
		done++
	}
}

// rejectRequest answers a usage request that is rejected as a whole, and counts it: none of its
// events reach aisa_usage_events_total.
func (h *Handler) rejectRequest(w http.ResponseWriter, status int, reason, msg string) {
	h.metrics.UsageRequestsRejected.WithLabelValues(reason).Inc()
	writeJSON(w, status, map[string]string{"error": msg})
}

// validateEvent verifies that required fields and numeric bounds conform to the usage contract.
func validateEvent(ev Event) error {
	if strings.TrimSpace(ev.RequestID) == "" {
		return errors.New("missing request_id")
	}
	if len(ev.RequestID) > maxLabel {
		return fmt.Errorf("request_id exceeds %d bytes", maxLabel)
	}
	if ev.Status < 100 || ev.Status > 599 {
		return fmt.Errorf("invalid status %d: must be an HTTP status code (100-599)", ev.Status)
	}
	if ev.PromptTokens < 0 {
		return errors.New("prompt_tokens cannot be negative")
	}
	if ev.CompletionTokens < 0 {
		return errors.New("completion_tokens cannot be negative")
	}
	if ev.LatencyMS < 0 {
		return errors.New("latency_ms cannot be negative")
	}
	if ev.TTFTMS < 0 {
		return errors.New("ttft_ms cannot be negative")
	}
	if len(ev.Consumer) > maxLabel {
		return fmt.Errorf("consumer exceeds %d bytes", maxLabel)
	}
	if len(ev.Model) > maxLabel {
		return fmt.Errorf("model exceeds %d bytes", maxLabel)
	}
	if len(ev.Backend) > maxLabel {
		return fmt.Errorf("backend exceeds %d bytes", maxLabel)
	}
	return nil
}

// recordEvent updates the metrics for a valid, non-duplicate event and returns the tokens to
// charge for it: the event's own, or an estimate when a successful request has none. The tokens
// and cost are also added to the group's own metrics when group is not empty (#154).
func (h *Handler) recordEvent(ev Event, group string) int64 {
	consumer := ev.Consumer
	if consumer == "" {
		consumer = metrics.ConsumerUnknown
	}
	statusStr := strconv.Itoa(int(ev.Status))

	h.metrics.Requests.WithLabelValues(consumer, ev.Model, ev.Backend, statusStr).Inc()

	tokens := quotas.AddTokens(int64(ev.PromptTokens), int64(ev.CompletionTokens))
	if usageMissing(ev) {
		// The tokens were used but not reported: a backend that does not stream usage, or a
		// client that disconnected mid-stream (#12). Counted, and charged by estimate, so the
		// request is not silently free. The estimate is kept apart from the exact tokens; the
		// latency and the time to the first token below are the request's own.
		h.metrics.UsageMissing.WithLabelValues(consumer, ev.Model, ev.Backend).Inc()
		var source string
		tokens, source = h.estimator.Estimate(consumer, ev.Model)
		if tokens > 0 {
			h.metrics.TokensEstimated.WithLabelValues(consumer, ev.Model, ev.Backend).Add(float64(tokens))
		}
		h.log.Debug("usage missing, estimated",
			"consumer", consumer, "model", ev.Model, "backend", ev.Backend,
			"tokens", tokens, "source", source, "request_id", ev.RequestID)
	} else if ev.Status >= 200 && ev.Status < 300 {
		h.estimator.Observe(consumer, ev.Model, tokens)
	}

	h.addTokensAndCost(ev, consumer, group)

	if ev.LatencyMS > 0 {
		h.metrics.Latency.WithLabelValues(ev.Model, ev.Backend).Observe(float64(ev.LatencyMS) / 1000.0)
	}
	if ev.TTFTMS > 0 {
		h.metrics.TTFT.WithLabelValues(ev.Model, ev.Backend).Observe(float64(ev.TTFTMS) / 1000.0)
	}

	h.log.Debug("usage event recorded",
		"consumer", consumer,
		"model", ev.Model,
		"backend", ev.Backend,
		"status", ev.Status,
		"prompt_tokens", ev.PromptTokens,
		"completion_tokens", ev.CompletionTokens,
		"request_id", ev.RequestID,
	)
	return tokens
}

// addTokensAndCost adds an event's reported tokens to aisa_tokens_total and their cost to
// aisa_cost_total, and both to the group's own metrics when group is not empty (#154).
func (h *Handler) addTokensAndCost(ev Event, consumer, group string) {
	if ev.PromptTokens > 0 {
		h.metrics.Tokens.WithLabelValues(consumer, ev.Model, ev.Backend, metrics.DirectionPrompt).Add(float64(ev.PromptTokens))
		if group != "" {
			h.metrics.GroupTokens.WithLabelValues(group, ev.Model, metrics.DirectionPrompt).Add(float64(ev.PromptTokens))
		}
	}
	if ev.CompletionTokens > 0 {
		h.metrics.Tokens.WithLabelValues(consumer, ev.Model, ev.Backend, metrics.DirectionCompletion).Add(float64(ev.CompletionTokens))
		if group != "" {
			h.metrics.GroupTokens.WithLabelValues(group, ev.Model, metrics.DirectionCompletion).Add(float64(ev.CompletionTokens))
		}
	}
	if h.pricer != nil && (ev.PromptTokens > 0 || ev.CompletionTokens > 0) {
		if price, ok := h.pricer.Lookup(ev.Model); ok {
			cost := price.Cost(int64(ev.PromptTokens), int64(ev.CompletionTokens))
			h.metrics.Cost.WithLabelValues(consumer, ev.Model, price.Currency).Add(cost)
			if group != "" {
				h.metrics.GroupCost.WithLabelValues(group, price.Currency).Add(cost)
			}
		}
	}
}

// usageMissing reports whether ev is a successful response without token counts. The contract
// reads that as usage the gateway did not see, not as no usage; missing, null, "0" and 0 all
// arrive here as zero.
func usageMissing(ev Event) bool {
	return ev.Status >= 200 && ev.Status < 300 && ev.PromptTokens == 0 && ev.CompletionTokens == 0
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
