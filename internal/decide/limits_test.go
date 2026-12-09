package decide

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"

	"github.com/hlan-net/aisa/internal/budgets"
	"github.com/hlan-net/aisa/internal/consumers"
	"github.com/hlan-net/aisa/internal/metrics"
	"github.com/hlan-net/aisa/internal/quotas"
)

// limitsSetup is a consumer with a quota and a budget, as the decision sees it.
type limitsSetup struct {
	quota  *fakeQuota
	budget *fakeBudget
	lookup fakeLookup
	opts   Options
	noQ    bool // quotas off
}

func newLimitsSetup() *limitsSetup {
	return &limitsSetup{
		quota: &fakeQuota{verdict: quotas.Verdict{
			Outcome: quotas.Allow, Limit: 200000, Used: 12500, ResetAfter: 1319500 * time.Millisecond,
		}},
		budget: &fakeBudget{verdict: budgets.Verdict{
			Outcome: budgets.Allow, Limit: 5000000, Used: 1200000, Remaining: 3800000,
			Period: "2026-11", OnExhausted: budgets.Downgrade, DowngradeTo: "qwen3",
		}},
		lookup: fakeLookup{keys: map[string]consumers.Consumer{
			"key-batch":   {Name: "batch-jobs", QuotaProfile: "batch"},
			"key-nolimit": {Name: "no-limit"},
		}},
	}
}

func (s *limitsSetup) handler() (*Handler, *metrics.Metrics) {
	m := metrics.New("test")
	s.opts.Budget = s.budget
	var q QuotaChecker = s.quota
	if s.noQ {
		q = nil
	}
	return New(s.lookup, q, m, slog.New(slog.NewTextHandler(io.Discard, nil)), s.opts), m
}

// getLimits calls GET /v1/limits with a key and returns the response.
func getLimits(t *testing.T, h *Handler, key string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, "/v1/limits", nil)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	h.Limits().ServeHTTP(rec, req)
	return rec
}

func TestLimits(t *testing.T) {
	quota := `{"tokens_per_hour":200000,"remaining":187500,"reset_seconds":1320}`
	budget := `{"monthly_tokens":5000000,"spent":1200000,"remaining":3800000,"period":"2026-11","on_exhausted":"downgrade"}`
	for _, tc := range []struct {
		name       string
		setup      func(*limitsSetup)
		key        string
		wantStatus int
		// wantBody is the JSON answer, or the error code of a refusal.
		wantBody   string
		wantResult [2]string
	}{
		{"a quota and a budget", nil, "key-batch", 200,
			`{"consumer":"batch-jobs","quota":` + quota + `,"budget":` + budget + `}`,
			[2]string{"batch-jobs", metrics.LimitsOK}},
		{"no budget", func(s *limitsSetup) { s.budget.verdict = budgets.Verdict{Outcome: budgets.NoBudget} }, "key-batch", 200,
			`{"consumer":"batch-jobs","quota":` + quota + `,"budget":null}`, [2]string{"batch-jobs", metrics.LimitsOK}},
		{"quotas off", func(s *limitsSetup) { s.noQ = true }, "key-batch", 200,
			`{"consumer":"batch-jobs","quota":null,"budget":` + budget + `}`, [2]string{"batch-jobs", metrics.LimitsOK}},
		{"Redis did not answer", func(s *limitsSetup) {
			s.quota.verdict = quotas.Verdict{Outcome: quotas.Allow, Limit: 200000, Err: errors.New("redis down")}
		}, "key-batch", 200,
			`{"consumer":"batch-jobs","quota":null,"budget":` + budget + `}`, [2]string{"batch-jobs", metrics.LimitsOK}},
		{"quota used up: 0 left, and still answered", func(s *limitsSetup) {
			s.quota.verdict = quotas.Verdict{Outcome: quotas.Exhausted, Limit: 100, Used: 140, ResetAfter: 30 * time.Second, RetryAfter: time.Minute}
		}, "key-batch", 200,
			`{"consumer":"batch-jobs","quota":{"tokens_per_hour":100,"remaining":0,"reset_seconds":30},"budget":` + budget + `}`,
			[2]string{"batch-jobs", metrics.LimitsOK}},
		{"the default quota profile", func(s *limitsSetup) { s.opts.DefaultQuotaProfile = "default" }, "key-nolimit", 200,
			`{"consumer":"no-limit","quota":` + quota + `,"budget":` + budget + `}`, [2]string{"no-limit", metrics.LimitsOK}},
		{"unknown key", nil, "nope", 401, "invalid_api_key", [2]string{metrics.ConsumerUnknown, metrics.ResultDenyAuth}},
		{"no key", nil, "", 401, "invalid_api_key", [2]string{metrics.ConsumerUnknown, metrics.ResultDenyAuth}},
		{"credentials cannot be verified", func(s *limitsSetup) { s.lookup.unavailable = true }, "key-batch", 503,
			"consumers_unavailable", [2]string{metrics.ConsumerUnknown, metrics.ResultUnavailable}},
		{"no quota profile, no default", nil, "key-nolimit", 403, "no_quota", [2]string{"no-limit", metrics.ResultNoQuota}},
		{"quota profile unreadable", func(s *limitsSetup) {
			s.quota.verdict = quotas.Verdict{Outcome: quotas.Unavailable, Err: quotas.ErrUnknownProfile}
		}, "key-batch", 503, "quota_unavailable", [2]string{"batch-jobs", metrics.ResultUnavailable}},
		{"budget unreadable", func(s *limitsSetup) {
			s.budget.verdict = budgets.Verdict{Outcome: budgets.Unavailable, Err: errors.New("broken")}
		}, "key-batch", 503, "budget_unavailable", [2]string{"batch-jobs", metrics.ResultUnavailable}},
		{"budget broken, read as for a free model", func(s *limitsSetup) {
			s.budget.verdict = budgets.Verdict{Outcome: budgets.Allow, Err: errors.New("broken")}
		}, "key-batch", 503, "budget_unavailable", [2]string{"batch-jobs", metrics.ResultUnavailable}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newLimitsSetup()
			if tc.setup != nil {
				tc.setup(s)
			}
			h, m := s.handler()
			rec := getLimits(t, h, tc.key)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.wantStatus, rec.Body)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("Content-Type %q", ct)
			}
			if tc.wantStatus == http.StatusOK {
				if got := strings.TrimSpace(rec.Body.String()); got != tc.wantBody {
					t.Errorf("body\n got %s\nwant %s", got, tc.wantBody)
				}
			} else if got := errorCode(t, rec); got != tc.wantBody {
				t.Errorf("error code %q, want %q", got, tc.wantBody)
			}
			if got := testutil.ToFloat64(m.LimitsRequests.WithLabelValues(tc.wantResult[0], tc.wantResult[1])); got != 1 {
				t.Errorf("aisa_limits_requests_total%v = %v, want 1", tc.wantResult, got)
			}
			if got := testutil.CollectAndCount(m.Decisions); got != 0 {
				t.Errorf("aisa_decisions_total has %d series; a limits request is no decision", got)
			}
			if got := histogramCounts(t, m, "aisa_decide_stage_duration_seconds", "stage"); len(got) != 0 {
				t.Errorf("aisa_decide_stage_duration_seconds counts = %v; a limits request is no decision", got)
			}
		})
	}
}

func errorCode(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Error struct{ Code string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("error body %q: %v", rec.Body, err)
	}
	return body.Error.Code
}

// The numbers are those the decision sends as headers at the same moment, and asking for them
// changes none of them.
func TestLimitsMatchTheDecision(t *testing.T) {
	s := newLimitsSetup()
	h, _ := s.handler()

	first := getLimits(t, h, "key-batch")
	req := httptest.NewRequest(http.MethodPost, "/v1/decide", strings.NewReader(`{"model":"qwen3"}`))
	req.Header.Set("Authorization", "Bearer key-batch")
	dec := httptest.NewRecorder()
	h.ServeHTTP(dec, req)
	if dec.Code != http.StatusOK {
		t.Fatalf("decision: %d", dec.Code)
	}
	second := getLimits(t, h, "key-batch")
	if first.Body.String() != second.Body.String() {
		t.Errorf("a second call answers otherwise:\n%s\n%s", first.Body, second.Body)
	}

	var got Limits
	if err := json.Unmarshal(first.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		header string
		value  int64
	}{
		{HeaderQuotaRemaining, got.Quota.Remaining},
		{HeaderQuotaReset, got.Quota.ResetSeconds},
		{HeaderBudgetRemaining, got.Budget.Remaining},
	} {
		if v := dec.Header().Get(c.header); v != strconv.FormatInt(c.value, 10) {
			t.Errorf("%s: the decision sends %q, limits says %d", c.header, v, c.value)
		}
	}
	// The budget is read for no model: its numbers do not depend on one.
	if want := []string{"batch-jobs/", "batch-jobs/qwen3", "batch-jobs/"}; strings.Join(s.budget.checked, " ") != strings.Join(want, " ") {
		t.Errorf("budget checks %q, want %q", s.budget.checked, want)
	}
}
