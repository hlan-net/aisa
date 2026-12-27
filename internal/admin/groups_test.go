package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/hlan-net/aisa/internal/budgets"
)

func decodeGroup(t *testing.T, w *httptest.ResponseRecorder) GroupItem {
	t.Helper()
	var item GroupItem
	if err := json.Unmarshal(w.Body.Bytes(), &item); err != nil {
		t.Fatalf("unmarshal %s: %v", w.Body.String(), err)
	}
	return item
}

func TestCreateConsumerWithGroup(t *testing.T) {
	h, mc, _ := setupTestHandler()
	w := serve(h, http.MethodPost, "/admin/api/consumers", `{"name": "chat-ui", "group": " retail-prod ", "generate_key": true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create status = %d: %s", w.Code, w.Body.String())
	}
	var resp CreateConsumerResponse
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp.Group != "retail-prod" {
		t.Errorf("response group = %q", resp.Group)
	}
	var decl map[string]string
	_ = json.Unmarshal(mc.pairs["aisa/consumers/chat-ui"], &decl)
	if decl["group"] != "retail-prod" {
		t.Errorf("declaration = %s", mc.pairs["aisa/consumers/chat-ui"])
	}

	// A group name aisa would refuse is refused here, and nothing is written.
	for _, group := range []string{"unknown", "-x", "a b", "."} {
		w := serve(h, http.MethodPost, "/admin/api/consumers", `{"name": "batch-jobs", "group": "`+group+`", "generate_key": true}`)
		if w.Code != http.StatusBadRequest {
			t.Errorf("group %q: %d", group, w.Code)
		}
	}
	if _, ok := mc.pairs["aisa/consumers/batch-jobs"]; ok {
		t.Error("a consumer with an invalid group was written")
	}
}

func TestSetGroup(t *testing.T) {
	h, mc, _ := setupTestHandler()
	key := "aisa/consumers/chat-ui"
	mc.pairs[key] = []byte(`{"quota_profile": "standard", "future_field": [1, 2]}`)

	// Put in a group: the other fields, also unknown ones, are kept.
	w := serve(h, http.MethodPut, "/admin/api/consumers/chat-ui/group", `{"group": "retail-prod"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("set status = %d: %s", w.Code, w.Body.String())
	}
	var decl map[string]any
	_ = json.Unmarshal(mc.pairs[key], &decl)
	if decl["group"] != "retail-prod" || decl["quota_profile"] != "standard" || decl["future_field"] == nil {
		t.Errorf("after set: %s", mc.pairs[key])
	}

	// Move to another group.
	if w = serve(h, http.MethodPut, "/admin/api/consumers/chat-ui/group", `{"group": "retail-test"}`); w.Code != http.StatusOK {
		t.Fatalf("move status = %d: %s", w.Code, w.Body.String())
	}
	_ = json.Unmarshal(mc.pairs[key], &decl)
	if decl["group"] != "retail-test" {
		t.Errorf("after move: %s", mc.pairs[key])
	}

	// Take out of its group.
	if w = serve(h, http.MethodPut, "/admin/api/consumers/chat-ui/group", `{"group": ""}`); w.Code != http.StatusOK {
		t.Fatalf("clear status = %d: %s", w.Code, w.Body.String())
	}
	decl = nil
	_ = json.Unmarshal(mc.pairs[key], &decl)
	if _, ok := decl["group"]; ok || decl["quota_profile"] != "standard" {
		t.Errorf("after clear: %s", mc.pairs[key])
	}
}

func TestSetGroupErrors(t *testing.T) {
	h, mc, _ := setupTestHandler()
	mc.pairs["aisa/consumers/chat-ui"] = []byte(`{}`)
	mc.pairs["aisa/consumers/broken"] = []byte(`not json`)

	for _, tc := range []struct {
		target, body string
		want         int
	}{
		{"/admin/api/consumers/chat-ui/group", `{"group": "unknown"}`, http.StatusBadRequest},
		{"/admin/api/consumers/chat-ui/group", `{"group": "a/b"}`, http.StatusBadRequest},
		{"/admin/api/consumers/chat-ui/group", `{"group": 5}`, http.StatusBadRequest},
		{"/admin/api/consumers/-x/group", `{"group": "g"}`, http.StatusBadRequest},
		{"/admin/api/consumers/nobody/group", `{"group": "g"}`, http.StatusNotFound},
		{"/admin/api/consumers/broken/group", `{"group": "g"}`, http.StatusConflict},
	} {
		if w := serve(h, http.MethodPut, tc.target, tc.body); w.Code != tc.want {
			t.Errorf("%s %s: %d, want %d", tc.target, tc.body, w.Code, tc.want)
		}
	}
	if string(mc.pairs["aisa/consumers/chat-ui"]) != `{}` || string(mc.pairs["aisa/consumers/broken"]) != `not json` {
		t.Error("a refused change was written")
	}

	mc.listErr = errors.New("consul down")
	if w := serve(h, http.MethodPut, "/admin/api/consumers/chat-ui/group", `{"group": "g"}`); w.Code != http.StatusInternalServerError {
		t.Errorf("consul down: %d", w.Code)
	}
	mc.listErr = nil
	mc.putErr = errors.New("denied")
	if w := serve(h, http.MethodPut, "/admin/api/consumers/chat-ui/group", `{"group": "g"}`); w.Code != http.StatusInternalServerError {
		t.Errorf("put denied: %d", w.Code)
	}
}

func TestWithGroup(t *testing.T) {
	for _, value := range []string{`null`, `[]`, `"x"`} {
		if _, err := withGroup([]byte(value), "g"); err == nil {
			t.Errorf("%s: no error", value)
		}
	}
}

func TestGroupBudgetsCRUD(t *testing.T) {
	h, mc, _ := setupTestHandler()
	h.opts.GroupBudgets = fakeUsage{"retail-prod": 900}
	mc.pairs["aisa/consumers/chat-ui"] = []byte(`{"group": "retail-prod"}`)
	mc.pairs["aisa/consumers/batch-jobs"] = []byte(`{"group": "retail-prod"}`)

	w := serve(h, http.MethodPut, "/admin/api/group-budgets/retail-prod", `{"monthly_tokens": 1000}`)
	if w.Code != http.StatusOK {
		t.Fatalf("put status = %d: %s", w.Code, w.Body.String())
	}
	stored := mc.pairs["aisa/budgets/groups/retail-prod"]
	if bud, err := budgets.Parse(stored); err != nil || bud != (budgets.Budget{MonthlyTokens: 1000, SoftRatio: budgets.DefaultSoftRatio, OnExhausted: budgets.Reject}) {
		t.Fatalf("stored %s: %+v, %v", stored, bud, err)
	}
	item := decodeGroup(t, w)
	if item.Group != "retail-prod" || !reflect.DeepEqual(item.Consumers, []string{"batch-jobs", "chat-ui"}) || item.Budget == nil ||
		item.Budget.Consumer != "" || item.Budget.SoftLimit != 800 || item.Budget.Usage == nil ||
		*item.Budget.Usage != (BudgetUsageItem{Period: "2026-10", Used: 900, Remaining: 100, Soft: true}) {
		t.Errorf("put response = %+v, budget %+v", item, item.Budget)
	}

	// Change, and read back.
	w = serve(h, http.MethodPut, "/admin/api/group-budgets/retail-prod",
		`{"monthly_tokens": 900, "on_exhausted": "downgrade", "downgrade_to": "qwen3"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("change status = %d: %s", w.Code, w.Body.String())
	}
	w = serve(h, http.MethodGet, "/admin/api/group-budgets/retail-prod", "")
	item = decodeGroup(t, w)
	if w.Code != http.StatusOK || item.Budget.MonthlyTokens != 900 || item.Budget.DowngradeTo != "qwen3" || !item.Budget.Usage.Exhausted {
		t.Errorf("get = %d %+v, budget %+v", w.Code, item, item.Budget)
	}

	checkGroupList(t, h, mc)

	// Remove: the group stays in the list while consumers name it, without a budget.
	if w = serve(h, http.MethodDelete, "/admin/api/group-budgets/retail-prod", ""); w.Code != http.StatusOK {
		t.Fatalf("delete status = %d: %s", w.Code, w.Body.String())
	}
	if _, ok := mc.pairs["aisa/budgets/groups/retail-prod"]; ok {
		t.Error("budget still in Consul")
	}
	if w = serve(h, http.MethodGet, "/admin/api/group-budgets/retail-prod", ""); w.Code != http.StatusNotFound {
		t.Errorf("get after delete = %d", w.Code)
	}
	if w = serve(h, http.MethodDelete, "/admin/api/group-budgets/retail-prod", ""); w.Code != http.StatusNotFound {
		t.Errorf("second delete = %d", w.Code)
	}
}

// checkGroupList checks that the list holds the groups with a budget and the groups that
// consumers name, each with its consumers, and nothing from the consumers' own budgets.
func checkGroupList(t *testing.T, h http.Handler, mc *mockConsul) {
	t.Helper()
	mc.pairs["aisa/consumers/notebook"] = []byte(`{"group": "research"}`)
	mc.pairs["aisa/consumers/refused"] = []byte(`{"group": "-bad"}`)
	mc.pairs["aisa/budgets/chat-ui"] = []byte(`{"monthly_tokens": 5}`)
	mc.pairs["aisa/budgets/groups/staging"] = []byte(`{"soft_ratio": 0.5}`)
	w := serve(h, http.MethodGet, "/admin/api/group-budgets", "")
	var list []GroupItem
	_ = json.Unmarshal(w.Body.Bytes(), &list)
	if w.Code != http.StatusOK || len(list) != 3 {
		t.Fatalf("list = %d %+v", w.Code, list)
	}
	if list[0].Group != "research" || list[0].Budget != nil || !reflect.DeepEqual(list[0].Consumers, []string{"notebook"}) {
		t.Errorf("group without a budget = %+v", list[0])
	}
	if list[1].Group != "retail-prod" || list[1].Budget == nil || len(list[1].Consumers) != 2 {
		t.Errorf("group with a budget = %+v", list[1])
	}
	if list[2].Group != "staging" || list[2].Budget.Status != "invalid" || list[2].Consumers == nil || len(list[2].Consumers) != 0 {
		t.Errorf("group without consumers = %+v, budget %+v", list[2], list[2].Budget)
	}
}

func TestGroupBudgetErrors(t *testing.T) {
	h, mc, _ := setupTestHandler()

	// A budget aisa would refuse is not saved.
	for _, body := range []string{`{"soft_ratio": 0.5}`, `{"monthly_tokens": 1, "on_exhausted": "downgrade"}`, `5`} {
		if w := serve(h, http.MethodPut, "/admin/api/group-budgets/retail-prod", body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", body, w.Code)
		}
	}
	if _, ok := mc.pairs["aisa/budgets/groups/retail-prod"]; ok {
		t.Error("an invalid budget was saved")
	}
	for _, name := range []string{"unknown", "-x", "a%20b", "%20"} {
		if w := serve(h, http.MethodPut, "/admin/api/group-budgets/"+name, `{"monthly_tokens": 1}`); w.Code != http.StatusBadRequest {
			t.Errorf("name %q: %d", name, w.Code)
		}
	}
	// Without usage, the budget is shown without it.
	mc.pairs["aisa/budgets/groups/retail-prod"] = []byte(`{"monthly_tokens": 10}`)
	if item := decodeGroup(t, serve(h, http.MethodGet, "/admin/api/group-budgets/retail-prod", "")); item.Budget.Usage != nil {
		t.Errorf("without usage: %+v", item.Budget)
	}

	mc.listErr = errors.New("consul down")
	for _, tc := range []struct{ method, target, body string }{
		{http.MethodGet, "/admin/api/group-budgets", ""},
		{http.MethodGet, "/admin/api/group-budgets/retail-prod", ""},
		{http.MethodPut, "/admin/api/group-budgets/retail-prod", `{"monthly_tokens": 1}`},
		{http.MethodDelete, "/admin/api/group-budgets/retail-prod", ""},
	} {
		if w := serve(h, tc.method, tc.target, tc.body); w.Code != http.StatusInternalServerError {
			t.Errorf("%s %s with Consul down: %d", tc.method, tc.target, w.Code)
		}
	}
	mc.listErr = nil
	mc.putErr = errors.New("denied")
	if w := serve(h, http.MethodPut, "/admin/api/group-budgets/retail-prod", `{"monthly_tokens": 1}`); w.Code != http.StatusInternalServerError {
		t.Errorf("put denied: %d", w.Code)
	}
	mc.delErr = errors.New("denied")
	if w := serve(h, http.MethodDelete, "/admin/api/group-budgets/retail-prod", ""); w.Code != http.StatusInternalServerError {
		t.Errorf("delete denied: %d", w.Code)
	}
}

// The folders below aisa/budgets/ are not consumers' budgets, and cannot be saved as one.
func TestBudgetReservedNames(t *testing.T) {
	h, mc, _ := setupTestHandler()
	for _, name := range reservedBudgetNames {
		_ = mc.Put(context.Background(), "aisa/consumers/"+name, []byte(`{}`))
		if w := serve(h, http.MethodPut, "/admin/api/budgets/"+name, `{"monthly_tokens": 1}`); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", name, w.Code)
		}
		if _, ok := mc.pairs["aisa/budgets/"+name]; ok {
			t.Errorf("budget %s was saved", name)
		}
	}
}
