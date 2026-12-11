package admin

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCreateBodiesAreBounded(t *testing.T) {
	h, mc, _ := setupTestHandler()
	huge := `{"name":"big","quota_profile":"` + strings.Repeat("x", maxBody) + `"}`
	for _, target := range []string{"/admin/api/consumers", "/admin/api/quotas"} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, newJSONRequest(http.MethodPost, target, huge))
		if w.Code != http.StatusBadRequest {
			t.Errorf("POST %s with a body above the limit: status %d, want 400", target, w.Code)
		}
	}
	if len(mc.pairs) != 0 {
		t.Errorf("an oversized body wrote to Consul: %v", mc.pairs)
	}
}

// What is validated, stored and answered is the request without the white space around its
// values: a namespace of spaces is no namespace, not an empty one in the declaration.
func TestCreateConsumerTrimsValues(t *testing.T) {
	h, mc, _ := setupTestHandler()
	w := httptest.NewRecorder()
	h.ServeHTTP(w, newJSONRequest(http.MethodPost, "/admin/api/consumers",
		`{"name":" chat-ui ","quota_profile":" standard ","namespace":" ","secret":"  ","default_model":" qwen3 "}`))
	if w.Code != http.StatusCreated {
		t.Fatalf("status %d, want 201: %s", w.Code, w.Body)
	}
	var resp CreateConsumerResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Name != "chat-ui" || resp.QuotaProfile != "standard" || resp.Namespace != "" || resp.Secret != "" || resp.DefaultModel != "qwen3" {
		t.Errorf("answer is not trimmed: %+v", resp.ConsumerItem)
	}
	var decl map[string]string
	if err := json.Unmarshal(mc.pairs["aisa/consumers/chat-ui"], &decl); err != nil {
		t.Fatalf("declaration: %v", err)
	}
	want := map[string]string{"quota_profile": "standard", "default_model": "qwen3"}
	if fmt.Sprint(decl) != fmt.Sprint(want) {
		t.Errorf("declaration = %v, want %v", decl, want)
	}
}
