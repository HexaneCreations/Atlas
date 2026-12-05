package notification

import (
	"github.com/hexane/atlas/internal/platform/errs"
)

// MaxForSeconds bounds for_seconds on an editable threshold rule: a day.
const MaxForSeconds = 86400

// ThresholdOverride is a node's own warn, crit and for values for a
// percent rule. A nil field inherits the global value.
type ThresholdOverride struct {
	Warn       *float64
	Crit       *float64
	ForSeconds *int
}

// IsEmpty reports whether every field inherits.
func (t ThresholdOverride) IsEmpty() bool {
	return t.Warn == nil && t.Crit == nil && t.ForSeconds == nil
}

// Thresholds are a percent rule's complete warn, crit and for values.
type Thresholds struct {
	Warn       float64
	Crit       float64
	ForSeconds int
}

// EffectiveThresholds are a percent rule's values as they apply to one
// node, with where each comes from: [SourceNode] or [SourceGlobal].
type EffectiveThresholds struct {
	Warn       float64
	Crit       float64
	ForSeconds int
	// Hysteresis is the effective margin; warn must stay above it.
	Hysteresis float64
	WarnSource EnabledSource
	CritSource EnabledSource
	ForSource  EnabledSource
}

// RequireThresholdTrigger rejects a trigger whose thresholds cannot be
// edited: only the percent rules have them.
func RequireThresholdTrigger(t Trigger) error {
	if !t.UsesThresholds() {
		return errs.New(errs.CodeInvalidArgument,
			"warn_threshold, crit_threshold and for_seconds apply only to the memory and disk usage rules").
			WithOp("notification.RequireThresholdTrigger").WithDetail("rule_key", string(t))
	}
	return nil
}

// Validate checks each field that is set on its own: a percentage in
// (0, 100], for_seconds in [0, MaxForSeconds], and warn not above crit when
// both are set.
func (t ThresholdOverride) Validate() error {
	const op = "notification.ThresholdOverride.Validate"
	if t.Warn != nil && (*t.Warn <= 0 || *t.Warn > 100) {
		return errs.New(errs.CodeInvalidArgument, "the warning threshold must be above 0 and at most 100 percent").
			WithOp(op).WithDetail("field", "warn_threshold")
	}
	if t.Crit != nil && (*t.Crit <= 0 || *t.Crit > 100) {
		return errs.New(errs.CodeInvalidArgument, "the critical threshold must be above 0 and at most 100 percent").
			WithOp(op).WithDetail("field", "crit_threshold")
	}
	if t.ForSeconds != nil && (*t.ForSeconds < 0 || *t.ForSeconds > MaxForSeconds) {
		return errs.New(errs.CodeInvalidArgument, "for_seconds must be between 0 and 86400 (24 hours)").
			WithOp(op).WithDetail("field", "for_seconds")
	}
	if t.Warn != nil && t.Crit != nil && *t.Warn > *t.Crit {
		return errs.New(errs.CodeInvalidArgument, "the warning threshold must not be above the critical threshold").
			WithOp(op).WithDetail("field", "warn_threshold")
	}
	return nil
}

// ValidateThresholds checks a percent rule's effective values: 0 < warn <=
// crit <= 100, for_seconds within [0, MaxForSeconds], and hysteresis below
// warn, so recovery has a bound above zero to cross.
func (r Rule) ValidateThresholds() error {
	const op = "notification.Rule.ValidateThresholds"
	if !r.Trigger.UsesThresholds() {
		return nil
	}
	if r.WarnThreshold == nil || r.CritThreshold == nil {
		return errs.New(errs.CodeInvalidArgument, "the rule has no warning or critical threshold").WithOp(op)
	}
	in := ThresholdOverride{Warn: r.WarnThreshold, Crit: r.CritThreshold, ForSeconds: &r.ForSeconds}
	if err := in.Validate(); err != nil {
		return err
	}
	if r.Hysteresis >= *r.WarnThreshold {
		return errs.New(errs.CodeInvalidArgument,
			"the warning threshold must be above the recovery margin of %g percent", r.Hysteresis).
			WithOp(op).WithDetail("field", "warn_threshold")
	}
	return nil
}

// effectiveThresholds resolves a percent rule's values for one subject;
// nil when the trigger has none or the global row is incomplete.
func effectiveThresholds(global, override *RuleSpec) *EffectiveThresholds {
	if global == nil || global.WarnThreshold == nil || global.CritThreshold == nil ||
		global.ForSeconds == nil || global.Hysteresis == nil {
		return nil
	}
	out := &EffectiveThresholds{
		Warn: *global.WarnThreshold, Crit: *global.CritThreshold, ForSeconds: *global.ForSeconds,
		Hysteresis: *global.Hysteresis,
		WarnSource: SourceGlobal, CritSource: SourceGlobal, ForSource: SourceGlobal,
	}
	if override == nil {
		return out
	}
	if override.WarnThreshold != nil {
		out.Warn, out.WarnSource = *override.WarnThreshold, SourceNode
	}
	if override.CritThreshold != nil {
		out.Crit, out.CritSource = *override.CritThreshold, SourceNode
	}
	if override.ForSeconds != nil {
		out.ForSeconds, out.ForSource = *override.ForSeconds, SourceNode
	}
	if override.Hysteresis != nil {
		out.Hysteresis = *override.Hysteresis
	}
	return out
}
