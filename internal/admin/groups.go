package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/hlan-net/aisa/internal/consumers"
)

const pathGroupBudgets = "/budgets/groups/"

// GroupItem is a group of consumers: the consumers that name it in their declarations, and its
// monthly budget at aisa/budgets/groups/<group> in Consul KV. Budget is absent for a group that
// consumers name and that has no budget.
type GroupItem struct {
	Group     string      `json:"group"`
	Consumers []string    `json:"consumers"`
	Budget    *BudgetItem `json:"budget,omitempty"`
}

// GroupRequest is the body of PUT /admin/api/consumers/{name}/group.
type GroupRequest struct {
	Group string `json:"group"`
}

// groupName returns the group named in the path, or writes the error and returns false.
func groupName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := strings.TrimSpace(r.PathValue("group"))
	if name == "" {
		writeError(w, http.StatusBadRequest, "group name is required")
		return "", false
	}
	if !consumers.ValidName(name) {
		writeError(w, http.StatusBadRequest, errInvalidGroupName)
		return "", false
	}
	return name, true
}

// groupMembers returns the consumers of each group, read from the consumers' declarations as
// aisa reads them; a declaration aisa refuses puts its consumer in no group.
func (h *Handler) groupMembers(ctx context.Context) (map[string][]string, error) {
	prefix := h.opts.ConsulPrefix + pathConsumers
	pairs, _, err := h.consul.List(ctx, prefix, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("list consumers: %w", err)
	}
	members := map[string][]string{}
	for _, p := range pairs {
		name := strings.TrimPrefix(p.Key, prefix)
		if name == "" || strings.Contains(name, "/") {
			continue
		}
		decl, err := consumers.ParseDeclaration(p.Value)
		if err != nil || decl.Group == "" {
			continue
		}
		members[decl.Group] = append(members[decl.Group], name)
	}
	for _, names := range members {
		sort.Strings(names)
	}
	return members, nil
}

// groupItem is the group with its consumers, and its budget when value is not nil.
func (h *Handler) groupItem(ctx context.Context, group string, members []string, value []byte) GroupItem {
	if members == nil {
		members = []string{}
	}
	item := GroupItem{Group: group, Consumers: members}
	if value != nil {
		bud := readBudgetItem(ctx, h.opts.GroupBudgets, group, value)
		item.Budget = &bud
	}
	return item
}

// fetchGroups lists the groups that have a budget or that consumers name.
func (h *Handler) fetchGroups(ctx context.Context) ([]GroupItem, error) {
	members, err := h.groupMembers(ctx)
	if err != nil {
		return nil, err
	}
	prefix := h.opts.ConsulPrefix + pathGroupBudgets
	pairs, _, err := h.consul.List(ctx, prefix, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("list group budgets: %w", err)
	}
	values := map[string][]byte{}
	for _, p := range pairs {
		name := strings.TrimPrefix(p.Key, prefix)
		if name == "" || strings.Contains(name, "/") {
			continue
		}
		values[name] = p.Value
	}
	items := make([]GroupItem, 0, len(values)+len(members))
	for name, value := range values {
		items = append(items, h.groupItem(ctx, name, members[name], value))
	}
	for name, names := range members {
		if _, ok := values[name]; !ok {
			items = append(items, h.groupItem(ctx, name, names, nil))
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Group < items[j].Group })
	return items, nil
}

func (h *Handler) listGroupBudgets(w http.ResponseWriter, r *http.Request) {
	items, err := h.fetchGroups(r.Context())
	if err != nil {
		h.log.Error("list groups failed", "error", err)
		writeError(w, http.StatusInternalServerError, "failed to list groups: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, items)
}

// writeGroup answers a group with its consumers and its budget, after a read or a write of the
// budget.
func (h *Handler) writeGroup(ctx context.Context, w http.ResponseWriter, status int, group string, value []byte) {
	members, err := h.groupMembers(ctx)
	if err != nil {
		h.log.Error("list group members failed", "group", group, "error", err)
		writeError(w, http.StatusInternalServerError, errConsulListPrefix+err.Error())
		return
	}
	writeJSON(w, status, h.groupItem(ctx, group, members[group], value))
}

func (h *Handler) getGroupBudget(w http.ResponseWriter, r *http.Request) {
	group, ok := groupName(w, r)
	if !ok {
		return
	}
	pair, err := h.lookup(r.Context(), h.opts.ConsulPrefix+pathGroupBudgets+group)
	if err != nil {
		h.log.Error("consul list group budget failed", "group", group, "error", err)
		writeError(w, http.StatusInternalServerError, errConsulListPrefix+err.Error())
		return
	}
	if pair == nil {
		writeError(w, http.StatusNotFound, "budget not found")
		return
	}
	h.writeGroup(r.Context(), w, http.StatusOK, group, pair.Value)
}

// putGroupBudget sets a group's budget, validated as aisa validates it when it reads the
// budgets. A group needs no consumers to have a budget: it can be set before they join.
func (h *Handler) putGroupBudget(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	group, ok := groupName(w, r)
	if !ok {
		return
	}
	bud, ok := readBudgetBody(w, r)
	if !ok {
		return
	}
	value := bud.Value()
	if err := h.consul.Put(ctx, h.opts.ConsulPrefix+pathGroupBudgets+group, value); err != nil {
		h.log.Error("consul put group budget failed", "group", group, "error", err)
		writeError(w, http.StatusInternalServerError, "consul put: "+err.Error())
		return
	}
	h.writeGroup(ctx, w, http.StatusOK, group, value)
}

func (h *Handler) deleteGroupBudget(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	group, ok := groupName(w, r)
	if !ok {
		return
	}
	key := h.opts.ConsulPrefix + pathGroupBudgets + group
	pair, err := h.lookup(ctx, key)
	if err != nil {
		h.log.Error("consul list group budget failed", "group", group, "error", err)
		writeError(w, http.StatusInternalServerError, errConsulListPrefix+err.Error())
		return
	}
	if pair == nil {
		writeError(w, http.StatusNotFound, "budget not found")
		return
	}
	if err := h.consul.Delete(ctx, key, false); err != nil {
		h.log.Error("consul delete group budget failed", "group", group, "error", err)
		writeError(w, http.StatusInternalServerError, "consul delete: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "group": group})
}

// setGroup puts a consumer in a group, moves it to another or, with an empty group, takes it out
// of its group. The declaration's other fields, also ones the admin interface does not know, are
// kept as they are.
func (h *Handler) setGroup(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	name, ok := consumerName(w, r)
	if !ok {
		return
	}
	var req GroupRequest
	if err := decodeBody(w, r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	group := strings.TrimSpace(req.Group)
	if group != "" && !consumers.ValidName(group) {
		writeError(w, http.StatusBadRequest, errInvalidGroupName)
		return
	}
	key := h.opts.ConsulPrefix + pathConsumers + name
	pair, err := h.lookup(ctx, key)
	if err != nil {
		h.log.Error("consul list consumer failed", "consumer", name, "error", err)
		writeError(w, http.StatusInternalServerError, errConsulListPrefix+err.Error())
		return
	}
	if pair == nil {
		writeError(w, http.StatusNotFound, "consumer not found")
		return
	}
	value, err := withGroup(pair.Value, group)
	if err != nil {
		writeError(w, http.StatusConflict, "the consumer's declaration cannot be read, so its group is not changed: "+err.Error())
		return
	}
	if err := h.consul.Put(ctx, key, value); err != nil {
		h.log.Error("consul put consumer failed", "consumer", name, "error", err)
		writeError(w, http.StatusInternalServerError, "consul put: "+err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "group": group})
}

// withGroup returns the declaration with its group set to group, or without a group when group
// is empty.
func withGroup(declaration []byte, group string) ([]byte, error) {
	var decl map[string]json.RawMessage
	if err := json.Unmarshal(declaration, &decl); err != nil {
		return nil, fmt.Errorf("want a JSON object: %w", err)
	}
	if decl == nil {
		return nil, errors.New("want a JSON object")
	}
	if group == "" {
		delete(decl, "group")
	} else {
		raw, err := json.Marshal(group)
		if err != nil {
			return nil, fmt.Errorf("encode group: %w", err)
		}
		decl["group"] = raw
	}
	return json.Marshal(decl)
}
