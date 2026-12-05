package v1

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/hexane/atlas/internal/core/notification"
	"github.com/hexane/atlas/internal/core/pageauthz"
	"github.com/hexane/atlas/internal/core/user"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/httpx"
)

// GlobalAlertRuleStore reads the global alert rules and edits the percent
// rules' default thresholds.
// Satisfied by [*github.com/hexane/atlas/internal/storage/notification.Repository].
type GlobalAlertRuleStore interface {
	ListGlobalRules(ctx context.Context) ([]notification.RuleSpec, error)
	SetGlobalThresholds(ctx context.Context, trigger notification.Trigger, t notification.Thresholds, updatedBy string) (notification.RuleSpec, error)
}

// GlobalAlertRuleResponse is one trigger's global rule.
type GlobalAlertRuleResponse struct {
	Key     string `json:"key"`
	Title   string `json:"title"`
	Enabled bool   `json:"enabled"`
	// WarnThreshold and CritThreshold are null for rules without them.
	WarnThreshold *float64 `json:"warn_threshold"`
	CritThreshold *float64 `json:"crit_threshold"`
	ForSeconds    int      `json:"for_seconds"`
	Hysteresis    float64  `json:"hysteresis"`
	// Editable is true for the rules whose thresholds and for_seconds may
	// be changed here: memory and disk usage.
	Editable  bool      `json:"editable"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

// ListGlobalAlertRulesResponse is GET /notifications/rules.
type ListGlobalAlertRulesResponse struct {
	Rules []GlobalAlertRuleResponse `json:"rules"`
}

// SetGlobalAlertRuleRequest is the body of PUT /notifications/rules/{ruleKey}.
// Every field is required: the global rule is what overrides inherit.
type SetGlobalAlertRuleRequest struct {
	WarnThreshold *float64 `json:"warn_threshold"`
	CritThreshold *float64 `json:"crit_threshold"`
	ForSeconds    *int     `json:"for_seconds"`
}

func presentGlobalRule(s notification.RuleSpec) GlobalAlertRuleResponse {
	out := GlobalAlertRuleResponse{
		Key: string(s.Trigger), WarnThreshold: s.WarnThreshold, CritThreshold: s.CritThreshold,
		Editable: s.Trigger.UsesThresholds(), UpdatedAt: s.UpdatedAt.UTC(), UpdatedBy: s.UpdatedBy,
	}
	if e, ok := notification.CatalogEntryFor(s.Trigger); ok {
		out.Title = e.Title
	}
	if s.Enabled != nil {
		out.Enabled = *s.Enabled
	}
	if s.ForSeconds != nil {
		out.ForSeconds = *s.ForSeconds
	}
	if s.Hysteresis != nil {
		out.Hysteresis = *s.Hysteresis
	}
	return out
}

// globalAlertRules authorizes like every other notification configuration
// endpoint: notifications.manage, fleet-wide.
func (h *Handler) globalAlertRules(r *http.Request, op string) (GlobalAlertRuleStore, error) {
	if err := h.requirePermission(r, user.PermissionNotificationsManage, pageauthz.PageNone); err != nil {
		return nil, err
	}
	if h.deps.GlobalAlertRules == nil {
		return nil, errs.New(errs.CodeUnavailable, "alert rules are not available on this instance").WithOp(op)
	}
	return h.deps.GlobalAlertRules, nil
}

// ListGlobalAlertRules lists every trigger's global rule.
func (h *Handler) ListGlobalAlertRules(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.ListGlobalAlertRules"
	store, err := h.globalAlertRules(r, op)
	if err != nil {
		return err
	}
	specs, err := store.ListGlobalRules(r.Context())
	if err != nil {
		return err
	}
	out := ListGlobalAlertRulesResponse{Rules: make([]GlobalAlertRuleResponse, 0, len(specs))}
	for _, s := range specs {
		out.Rules = append(out.Rules, presentGlobalRule(s))
	}
	httpx.JSON(w, r, http.StatusOK, out)
	return nil
}

// SetGlobalAlertRule sets a percent rule's default thresholds and for_seconds.
func (h *Handler) SetGlobalAlertRule(w http.ResponseWriter, r *http.Request) error {
	const op = "v1.Handler.SetGlobalAlertRule"
	store, err := h.globalAlertRules(r, op)
	if err != nil {
		return err
	}
	key, err := notification.ParseRuleKey(r.PathValue("ruleKey"))
	if err != nil {
		return err
	}
	if err := notification.RequireThresholdTrigger(key); err != nil {
		return err
	}
	var req SetGlobalAlertRuleRequest
	if err := decodeStrict(r, &req); err != nil {
		return err
	}
	for _, f := range []struct {
		name    string
		missing bool
	}{
		{"warn_threshold", req.WarnThreshold == nil}, {"crit_threshold", req.CritThreshold == nil}, {"for_seconds", req.ForSeconds == nil},
	} {
		if f.missing {
			return errs.New(errs.CodeInvalidArgument, "%s is required for the default rule", f.name).WithOp(op).WithDetail("field", f.name)
		}
	}
	t := notification.Thresholds{Warn: *req.WarnThreshold, Crit: *req.CritThreshold, ForSeconds: *req.ForSeconds}
	if err := (notification.ThresholdOverride{Warn: &t.Warn, Crit: &t.Crit, ForSeconds: &t.ForSeconds}).Validate(); err != nil {
		return err
	}
	spec, err := store.SetGlobalThresholds(r.Context(), key, t, actorName(r))
	if err != nil {
		return err
	}
	logAdminAction(r, "global alert rule set", slog.String("rule_key", string(key)),
		slog.Float64("warn_threshold", t.Warn), slog.Float64("crit_threshold", t.Crit), slog.Int("for_seconds", t.ForSeconds))
	httpx.JSON(w, r, http.StatusOK, presentGlobalRule(spec))
	return nil
}
