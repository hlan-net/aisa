package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/redis/go-redis/v9"

	"github.com/hlan-net/aisa/internal/budgets"
	"github.com/hlan-net/aisa/internal/config"
	"github.com/hlan-net/aisa/internal/consul"
	"github.com/hlan-net/aisa/internal/consumers"
	"github.com/hlan-net/aisa/internal/metrics"
	"github.com/hlan-net/aisa/internal/pricing"
)

// fakeConsulKV answers Consul's KV list for a fixed set of keys; a blocking query waits until
// the client gives up, as nothing changes.
func fakeConsulKV(t *testing.T, kv map[string]string) *consul.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("index") != "" {
			<-r.Context().Done()
			return
		}
		prefix := strings.TrimPrefix(r.URL.Path, "/v1/kv/")
		type entry struct {
			Key   string
			Value []byte
		}
		var out []entry
		for k, v := range kv {
			if strings.HasPrefix(k, prefix) {
				out = append(out, entry{Key: k, Value: []byte(v)})
			}
		}
		w.Header().Set("X-Consul-Index", "7")
		if len(out) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	cc, err := consul.New(consul.Options{Addr: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return cc
}

func waitReady(t *testing.T, ready func(context.Context) error) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for ready(context.Background()) != nil {
		if time.Now().After(deadline) {
			t.Fatal("not ready in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// The group budgets are read from aisa/budgets/groups/, bound priced models, and report their
// loads and gauges in the aisa_group_budget_* metrics (#153).
func TestNewGroupBudgets(t *testing.T) {
	cc := fakeConsulKV(t, map[string]string{
		"aisa/budgets/groups/retail-prod": `{"monthly_tokens": 100, "on_exhausted": "downgrade", "downgrade_to": "qwen3"}`,
		"aisa/budgets/groups/broken":      `{}`,
		"aisa/budgets/chat-ui":            `{"monthly_tokens": 5}`,
		"aisa/pricing/cloud-large":        `{"input_per_1k": 0.003, "output_per_1k": 0.015, "currency": "EUR"}`,
	})
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	m := metrics.New("test")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	cfg := config.Config{Timezone: "UTC"}
	cfg.Consul.Prefix = "aisa"
	prices := pricing.New(consul.KVPrefix{Client: cc, Prefix: "aisa/pricing/", What: "model prices"}, log, pricing.Options{})
	go prices.Run(ctx)
	waitReady(t, prices.Ready)

	monthly, set := newGroupBudgets(cfg, cc, rdb, prices, m, log)
	go set.Run(ctx)
	waitReady(t, set.Ready)

	if names := set.Names(); len(names) != 1 || names[0] != "retail-prod" {
		t.Errorf("group budgets = %v, want retail-prod only", names)
	}
	if v := monthly.Check(ctx, "retail-prod", "cloud-large"); v.Outcome != budgets.Allow || !v.Applies || v.Limit != 100 {
		t.Errorf("retail-prod on a priced model: %+v", v)
	}
	if v := monthly.Check(ctx, "broken", "cloud-large"); v.Outcome != budgets.Unavailable {
		t.Errorf("a broken group budget: %+v, want Unavailable", v)
	}
	if v := monthly.Check(ctx, "retail-prod", "qwen3"); v.Applies {
		t.Errorf("a free model is bounded: %+v", v)
	}
	if err := monthly.Charge(ctx, "retail-prod", 100, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if v := monthly.Check(ctx, "retail-prod", "cloud-large"); v.Outcome != budgets.Exhausted || v.DowngradeTo != "qwen3" {
		t.Errorf("after 100 tokens: %+v", v)
	}
	if mr.Exists("aisa:group-budget:{retail-prod}:"+time.Now().UTC().Format("2006-01")) == false {
		t.Errorf("no counter under aisa:group-: %v", mr.Keys())
	}
	period, _ := monthly.Period(time.Now())
	for name, tc := range map[string]struct{ got, want float64 }{
		"aisa_group_budgets":              {testutil.ToFloat64(m.GroupBudgets), 1},
		"aisa_group_budgets_invalid":      {testutil.ToFloat64(m.GroupBudgetsInvalid), 1},
		"group budget loads ok":           {testutil.ToFloat64(m.GroupBudgetLoads.WithLabelValues(metrics.LoadOK)), 1},
		"aisa_group_budget_limit":         {testutil.ToFloat64(m.GroupBudgetLimit.WithLabelValues("retail-prod", period)), 100},
		"aisa_group_budget_spent":         {testutil.ToFloat64(m.GroupBudgetSpent.WithLabelValues("retail-prod", period)), 100},
		"consumers' aisa_budget_spent":    {float64(testutil.CollectAndCount(m.BudgetSpent)), 0},
		"consumers' aisa_budgets touched": {testutil.ToFloat64(m.Budgets), 0},
	} {
		if tc.got != tc.want {
			t.Errorf("%s = %v, want %v", name, tc.got, tc.want)
		}
	}
}

// A failed read of the group budgets is counted as an error, and changes neither gauge.
func TestObserveGroupBudgetsError(t *testing.T) {
	m := metrics.New("test")
	observeGroupBudgets(m, budgets.LoadStats{Err: context.DeadlineExceeded, Valid: 9}, nil)
	observeGroupBudgets(m, budgets.LoadStats{Valid: 2, Invalid: 1}, nil)
	if n := testutil.ToFloat64(m.GroupBudgetLoads.WithLabelValues(metrics.LoadError)); n != 1 {
		t.Errorf("group budget loads error = %v, want 1", n)
	}
	if n := testutil.ToFloat64(m.GroupBudgets); n != 2 {
		t.Errorf("aisa_group_budgets = %v, want 2", n)
	}
}

// The ledger charges the group a consumer's declaration names now; a consumer that is not
// declared, or whose declaration cannot be read, charges none.
func TestGroupOf(t *testing.T) {
	cc := fakeConsulKV(t, map[string]string{
		"aisa/consumers/chat-ui":    `{"quota_profile": "interactive", "group": "retail-prod"}`,
		"aisa/consumers/batch-jobs": `{"quota_profile": "batch"}`,
		"aisa/consumers/typo":       `{"group": "retail prod"}`,
	})
	d := consumers.NewDeclarations(consul.KVPrefix{Client: cc, Prefix: "aisa/consumers/", What: "consumer declarations"},
		slog.New(slog.NewTextHandler(io.Discard, nil)), consumers.DeclarationOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go d.Run(ctx)
	waitReady(t, d.Ready)

	of := groupOf(d)
	for consumer, want := range map[string]string{"chat-ui": "retail-prod", "batch-jobs": "", "typo": "", "nobody": ""} {
		if got := of(consumer); got != want {
			t.Errorf("groupOf(%s) = %q, want %q", consumer, got, want)
		}
	}
}
