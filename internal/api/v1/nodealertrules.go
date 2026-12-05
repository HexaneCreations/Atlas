package v1

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/hexane/atlas/internal/api/session"
	"github.com/hexane/atlas/internal/core/notification"
	"github.com/hexane/atlas/internal/core/pageauthz"
	"github.com/hexane/atlas/internal/core/user"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/httpx"
)

// NodeAlertRuleStore enables and disables catalog alert rules per node.
// Satisfied by [*github.com/hexane/atlas/internal/storage/notification.Repository].
type NodeAlertRuleStore interface {
	ListNodeRules(ctx context.Context, nodeID string) ([]notification.NodeRule, error)
	SetNodeRuleEnabled(ctx context.Context, nodeID string, trigger notification.Trigger, enabled bool, updatedBy string) (notification.NodeRule, error)
	// ClearNodeRuleEnabled removes the node's enabled override; removing one
	// that does not exist is not an error.
	ClearNodeRuleEnabled(ctx context.Context, nodeID string, trigger notification.Trigger, updatedBy string) (notification.NodeRule, error)
	// SetNodeRuleThresholds replaces the node's warn, crit and for override
	// of a percent rule (nil fields inherit) and, when enabled is not nil,
	// its enabled override too, in one change.
	SetNodeRuleThresholds(ctx context.Context, nodeID string, trigger notification.Trigger,
		enabled *bool, t notification.ThresholdOverride, updatedBy string) (notification.NodeRule, error)
	// ClearNodeRuleThresholds makes the node's warn, crit and for inherit.
	ClearNodeRuleThresholds(ctx context.Context, nodeID string, trigger notification.Trigger, updatedBy string) (notification.NodeRule, error)
}

// NodeAlertRuleResponse is one catalog rule as it applies to a node.
type NodeAlertRuleResponse struct {
	Key             string `json:"key"`
	Area            string `json:"area"`
	Title           string `json:"title"`
	Description     string `json:"description"`
	DefaultSeverity string `json:"default_severity"`
	DefaultEnabled  bool   `json:"default_enabled"`
	// GlobalEnabled is the global rule's value, null when there is none.
	GlobalEnabled *bool `json:"global_enabled"`
	// Override is the node's own value, null when it inherits.
	Override *bool `json:"override"`
	// Enabled is the effective value; Source says where it comes from.
	Enabled bool   `json:"enabled"`
	Source  string `json:"source"`
	// Thresholds are set for the memory and disk usage rules only.
	Thresholds *RuleThresholdsResponse `json:"thresholds,omitempty"`
}

// RuleThresholdsResponse is a percent rule's effective values. Each source
// is "node" (custom on this node) or "global" (inherited).
type RuleThresholdsResponse struct {
	WarnThreshold float64 `json:"warn_threshold"`
	CritThreshold float64 `json:"crit_threshold"`
	ForSeconds    int     `json:"for_seconds"`
	// Hysteresis is the recovery margin; the warning threshold must stay
	// above it.
	Hysteresis float64 `json:"hysteresis"`
	WarnSource string  `json:"warn_source"`
	CritSource string  `json:"crit_source"`
	ForSource  string  `json:"for_source"`
}

// ListNodeAlertRulesResponse is GET /nodes/{nodeID}/alert-rules.
type ListNodeAlertRulesResponse struct {
	NodeID string                  `json:"node_id"`
	Rules  []NodeAlertRuleResponse `json:"rules"`
}

// SetMonitorAlertRuleRequest is the body of PUT
// /monitors/{monitorID}/alert-rules/{ruleKey}.
type SetMonitorAlertRuleRequest struct {
	Enabled *bool `json:"enabled"`
}

// SetNodeAlertRuleRequest is the body of PUT /nodes/{nodeID}/alert-rules/{ruleKey}.
//
// Enabled, when present, sets the enabled override. Naming any of
// warn_threshold, crit_threshold or for_seconds replaces all three as a
// set: a field that is null or left out inherits the global value. A body
// with none of them leaves the stored thresholds as they are.
type SetNodeAlertRuleRequest struct {
	Enabled       optional[bool]    `json:"enabled"`
	WarnThreshold optional[float64] `json:"warn_threshold"`
	CritThreshold optional[float64] `json:"crit_threshold"`
	ForSeconds    optional[int]     `json:"for_seconds"`
}

func (r SetNodeAlertRuleRequest) hasThresholds() bool {
	return r.WarnThreshold.Set || r.CritThreshold.Set || r.ForSeconds.Set
}

// optional is a JSON field that tells "absent" from "null": Set is true
// whenever the key is present, and Value is nil for null.
type optional[T any] struct {
	Set   bool
	Value *T
}

// logOptional logs v's value, or "inherit" when it is nil.
func logOptional[T any](key string, v *T) slog.Attr {
	if v == nil {
		return slog.String(key, "inherit")
	}
	return slog.Any(key, *v)
}

func (o *optional[T]) UnmarshalJSON(b []byte) error {
	o.Set = true
	if string(b) == "null" {
		o.Value = nil
		return nil
	}
	var v T
	if err := json.Unmarshal(b, &v); err != nil {
		return err
	}
	o.Value = &v
	return nil
}

func presentNodeRule(r notification.NodeRule) NodeAlertRuleResponse {
	return NodeAlertRuleResponse{
		Key: string(r.Key), Area: string(r.Area), Title: r.Title, Description: r.Description,
		DefaultSeverity: string(r.DefaultSeverity), DefaultEnabled: r.DefaultEnabled,
		GlobalEnabled: r.GlobalEnabled, Override: r.Override, Enabled: r.Enabled, Source: string(r.Source),
		Thresholds: presentThresholds(r.Thresholds),
	}
}

func presentThresholds(t *notification.EffectiveThresholds) *RuleThresholdsResponse {
	if t == nil {
		return nil
	}
	return &RuleThresholdsResponse{
		WarnThreshold: t.Warn, CritThreshold: t.Crit, ForSeconds: t.ForSeconds, Hysteresis: t.Hysteresis,
		WarnSource: string(t.WarnSource), CritSource: string(t.CritSource), ForSource: string(t.ForSource),
	}
}

// nodeAlertRules authorizes the caller like muting does: a rule change
// silences or un-silences a node for everyone.
func (h *Handler) nodeAlertRules(r *http.Request, op string) (NodeAlertRuleStore, error) {
	if err := h.requirePermission(r, user.PermissionNotificationsManage, pageauthz.PageNone); err != nil {
		return nil, err
	}
	if h.deps.NodeAlertRules == nil {
		return nil, errs.New(errs.CodeUnavailable, "node alert rules are not available on this instance").WithOp(op)
	}
	return h.deps.NodeAlertRules, nil
}

func actorName(r *http.Request) string {
	principal, _ := session.PrincipalFrom(r.Context())
	return principal.Username
}

// ListNodeAlertRules lists every catalog rule with its effective value for the node.
func (h *Handler) ListNodeAlertRules(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.ListNodeAlertRules"
	store, err := h.nodeAlertRules(r, op)
	if err != nil {
		return err
	}
	nodeID := r.PathValue("nodeID")
	rules, err := store.ListNodeRules(r.Context(), nodeID)
	if err != nil {
		return err
	}
	out := ListNodeAlertRulesResponse{NodeID: nodeID, Rules: make([]NodeAlertRuleResponse, 0, len(rules))}
	for _, rule := range rules {
		out.Rules = append(out.Rules, presentNodeRule(rule))
	}
	httpx.JSON(w, r, http.StatusOK, out)
	return nil
}

// SetNodeAlertRule overrides whether one rule is enabled for the node.
func (h *Handler) SetNodeAlertRule(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.SetNodeAlertRule"
	store, err := h.nodeAlertRules(r, op)
	if err != nil {
		return err
	}
	key, err := notification.ParseRuleKey(r.PathValue("ruleKey"))
	if err != nil {
		return err
	}
	var req SetNodeAlertRuleRequest
	if err := decodeStrict(r, &req); err != nil {
		return err
	}
	if req.Enabled.Set && req.Enabled.Value == nil {
		return errs.New(errs.CodeInvalidArgument, "enabled must be true or false").WithOp(op).WithDetail("field", "enabled")
	}
	if !req.Enabled.Set && !req.hasThresholds() {
		return errs.New(errs.CodeInvalidArgument, "enabled or a threshold is required").WithOp(op).WithDetail("field", "enabled")
	}

	nodeID := r.PathValue("nodeID")
	var rule notification.NodeRule
	if req.hasThresholds() {
		if err := notification.RequireThresholdTrigger(key); err != nil {
			return err
		}
		t := notification.ThresholdOverride{
			Warn: req.WarnThreshold.Value, Crit: req.CritThreshold.Value, ForSeconds: req.ForSeconds.Value,
		}
		if err := t.Validate(); err != nil {
			return err
		}
		rule, err = store.SetNodeRuleThresholds(r.Context(), nodeID, key, req.Enabled.Value, t, actorName(r))
	} else {
		rule, err = store.SetNodeRuleEnabled(r.Context(), nodeID, key, *req.Enabled.Value, actorName(r))
	}
	if err != nil {
		return err
	}
	attrs := []slog.Attr{slog.String("node_id", nodeID), slog.String("rule_key", string(key))}
	if req.Enabled.Value != nil {
		attrs = append(attrs, slog.Bool("enabled", *req.Enabled.Value))
	}
	if req.hasThresholds() {
		attrs = append(attrs, logOptional("warn_threshold", req.WarnThreshold.Value),
			logOptional("crit_threshold", req.CritThreshold.Value), logOptional("for_seconds", req.ForSeconds.Value))
	}
	logAdminAction(r, "node alert rule set", attrs...)
	httpx.JSON(w, r, http.StatusOK, presentNodeRule(rule))
	return nil
}

// ResetNodeAlertRule removes the node's override so the rule inherits again.
func (h *Handler) ResetNodeAlertRule(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.ResetNodeAlertRule"
	store, err := h.nodeAlertRules(r, op)
	if err != nil {
		return err
	}
	key, err := notification.ParseRuleKey(r.PathValue("ruleKey"))
	if err != nil {
		return err
	}
	nodeID := r.PathValue("nodeID")
	// ?part=thresholds resets the warn, crit and for override only; without
	// it the enabled override is reset, as before.
	switch part := r.URL.Query().Get("part"); part {
	case "":
		_, err = store.ClearNodeRuleEnabled(r.Context(), nodeID, key, actorName(r))
	case "thresholds":
		if err := notification.RequireThresholdTrigger(key); err != nil {
			return err
		}
		_, err = store.ClearNodeRuleThresholds(r.Context(), nodeID, key, actorName(r))
	default:
		return errs.New(errs.CodeInvalidArgument, "part must be thresholds or left out").WithOp(op).WithDetail("field", "part")
	}
	if err != nil {
		return err
	}
	logAdminAction(r, "node alert rule reset", slog.String("node_id", nodeID), slog.String("rule_key", string(key)),
		slog.String("part", r.URL.Query().Get("part")))
	w.WriteHeader(http.StatusNoContent)
	return nil
}
