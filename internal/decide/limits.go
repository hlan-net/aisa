package decide

import (
	"context"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"

	"github.com/hlan-net/aisa/internal/budgets"
	"github.com/hlan-net/aisa/internal/consumers"
	"github.com/hlan-net/aisa/internal/metrics"
	"github.com/hlan-net/aisa/internal/quotas"
)

// Limits is the answer of GET /v1/limits: what is left of a consumer's token quota and monthly
// budget, the numbers the decision would send as headers at the same moment (#151).
type Limits struct {
	Consumer string `json:"consumer"`
	// Quota is nil when quotas are off, or when the consumer's usage could not be read.
	Quota *QuotaLimits `json:"quota"`
	// Budget is nil when the consumer has no budget, or budgets are off.
	Budget *BudgetLimits `json:"budget"`
}

// QuotaLimits is the consumer's token quota: X-Aisa-Quota-Remaining and X-Aisa-Quota-Reset.
type QuotaLimits struct {
	TokensPerHour int64 `json:"tokens_per_hour"`
	Remaining     int64 `json:"remaining"`
	ResetSeconds  int64 `json:"reset_seconds"`
}

// BudgetLimits is the consumer's monthly budget: X-Aisa-Budget-Remaining, and what it is made of.
type BudgetLimits struct {
	MonthlyTokens int64  `json:"monthly_tokens"`
	Spent         int64  `json:"spent"`
	Remaining     int64  `json:"remaining"`
	Period        string `json:"period"`
	OnExhausted   string `json:"on_exhausted"`
}

// Limits returns the handler of GET /v1/limits, built on the decision's own lookups. It
// authenticates the consumer as the decision does, and reads its quota and budget without
// charging either: the request uses no tokens.
func (h *Handler) Limits() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		consumer, result := h.limits(w, r)
		h.metrics.LimitsRequests.WithLabelValues(consumer, result).Inc()
	})
}

// limits answers the request and returns the consumer and result labels it is counted under.
func (h *Handler) limits(w http.ResponseWriter, r *http.Request) (string, string) {
	log := h.log.With("request_id", r.Header.Get(HeaderRequestID), "endpoint", "limits")
	// Not timed: the decision's stage histogram covers /v1/decide only.
	consumer, d := h.authenticate(r, log, false)
	if d != nil {
		writeError(w, d.status, d.typ, d.code, d.msg)
		return metrics.ConsumerUnknown, d.result
	}
	if consumer.QuotaProfile == "" {
		if h.opts.DefaultQuotaProfile == "" {
			// As the decision answers: aisa serves no consumer without a limit, so there is no
			// limit to report either.
			writeError(w, http.StatusForbidden, "invalid_request_error", "no_quota",
				"the consumer has no quota profile, and aisa serves no consumer without a limit")
			return consumer.Name, metrics.ResultNoQuota
		}
		consumer.QuotaProfile = h.opts.DefaultQuotaProfile
	}
	quota, d := h.quotaLimits(r.Context(), log, consumer)
	if d != nil {
		writeError(w, d.status, d.typ, d.code, d.msg)
		return consumer.Name, d.result
	}
	budget, d := h.budgetLimits(r.Context(), log, consumer.Name)
	if d != nil {
		writeError(w, d.status, d.typ, d.code, d.msg)
		return consumer.Name, d.result
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(Limits{Consumer: consumer.Name, Quota: quota, Budget: budget})
	return consumer.Name, metrics.LimitsOK
}

// quotaLimits reads the consumer's quota as the decision does, without denying an exhausted
// one: its remaining is 0. It is nil when quotas are off or the usage could not be read, the
// cases in which the decision sends no quota headers.
func (h *Handler) quotaLimits(ctx context.Context, log *slog.Logger, c consumers.Consumer) (*QuotaLimits, *denial) {
	if h.quota == nil {
		return nil, nil
	}
	v := h.quota.Check(ctx, c)
	switch {
	case v.Outcome == quotas.Unavailable:
		log.Error("cannot read the quota", "consumer", c.Name, "profile", c.QuotaProfile, "error", v.Err)
		return nil, &denial{
			status: http.StatusServiceUnavailable, result: metrics.ResultUnavailable,
			typ: "server_error", code: "quota_unavailable", msg: "aisa cannot read the token quota at the moment",
		}
	case v.Err != nil:
		return nil, nil
	}
	return &QuotaLimits{
		TokensPerHour: v.Limit,
		Remaining:     max(v.Limit-v.Used, 0),
		ResetSeconds:  max(int64(math.Ceil(v.ResetAfter.Seconds())), 0),
	}, nil
}

// budgetLimits reads the consumer's monthly budget. Unlike the decision, which lets a request to
// a free model through a broken budget, it fails on one: there is no request here that the
// budget does not bound, only the budget to report.
func (h *Handler) budgetLimits(ctx context.Context, log *slog.Logger, consumer string) (*BudgetLimits, *denial) {
	if h.budget == nil {
		return nil, nil
	}
	// No model: the numbers of a budget do not depend on the model a request asks for.
	v := h.budget.Check(ctx, consumer, "")
	if v.Outcome == budgets.NoBudget {
		return nil, nil
	}
	if v.Outcome == budgets.Unavailable || v.Err != nil {
		log.Error("cannot read the budget", "consumer", consumer, "error", v.Err)
		return nil, budgetUnavailable()
	}
	return &BudgetLimits{
		MonthlyTokens: v.Limit, Spent: v.Used, Remaining: v.Remaining,
		Period: v.Period, OnExhausted: v.OnExhausted,
	}, nil
}
