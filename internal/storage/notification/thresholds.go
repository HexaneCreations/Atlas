package notification

import (
	"context"

	corenotification "github.com/hexane/atlas/internal/core/notification"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/id"
	"github.com/jackc/pgx/v5"
)

// SetNodeRuleThresholds replaces nodeID's warn, crit and for override for a
// percent rule; a nil field inherits the global value. enabled, when not
// nil, is set in the same change; nil keeps the stored enabled override.
// The effective rule is validated before the change commits.
func (r *Repository) SetNodeRuleThresholds(
	ctx context.Context, nodeID string, trigger corenotification.Trigger,
	enabled *bool, t corenotification.ThresholdOverride, updatedBy string,
) (corenotification.NodeRule, error) {
	const op = "notification.Repository.SetNodeRuleThresholds"
	if err := corenotification.RequireThresholdTrigger(trigger); err != nil {
		return corenotification.NodeRule{}, err
	}
	if err := t.Validate(); err != nil {
		return corenotification.NodeRule{}, err
	}
	return r.changeNodeRule(ctx, op, nodeID, trigger, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			INSERT INTO notification_rules (id, trigger, node_id, enabled, warn_threshold, crit_threshold, for_seconds,
				updated_at, updated_by)
			VALUES ($1, $2, $3, $4, $5, $6, $7, now(), $8)
			`+ruleScopeConflict+` DO UPDATE SET
				enabled = COALESCE(EXCLUDED.enabled, notification_rules.enabled),
				warn_threshold = EXCLUDED.warn_threshold, crit_threshold = EXCLUDED.crit_threshold,
				for_seconds = EXCLUDED.for_seconds, updated_at = now(), updated_by = EXCLUDED.updated_by`,
			id.New(), string(trigger), nodeID, enabled, t.Warn, t.Crit, t.ForSeconds, updatedBy); err != nil {
			return err
		}
		if err := deleteEmptyNodeOverride(ctx, tx, nodeID, trigger); err != nil {
			return err
		}
		return validateNodeRule(ctx, tx, nodeID, trigger)
	})
}

// ClearNodeRuleThresholds makes nodeID's warn, crit and for inherit again,
// keeping any other override field. The row is deleted once nothing in it
// is overridden. Clearing thresholds that are not overridden is not an
// error.
func (r *Repository) ClearNodeRuleThresholds(
	ctx context.Context, nodeID string, trigger corenotification.Trigger, updatedBy string,
) (corenotification.NodeRule, error) {
	const op = "notification.Repository.ClearNodeRuleThresholds"
	if err := corenotification.RequireThresholdTrigger(trigger); err != nil {
		return corenotification.NodeRule{}, err
	}
	return r.changeNodeRule(ctx, op, nodeID, trigger, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			UPDATE notification_rules
			SET warn_threshold = NULL, crit_threshold = NULL, for_seconds = NULL, updated_at = now(), updated_by = $3
			WHERE trigger = $1 AND node_id = $2
			  AND (warn_threshold IS NOT NULL OR crit_threshold IS NOT NULL OR for_seconds IS NOT NULL)`,
			string(trigger), nodeID, updatedBy); err != nil {
			return err
		}
		if err := deleteEmptyNodeOverride(ctx, tx, nodeID, trigger); err != nil {
			return err
		}
		return validateNodeRule(ctx, tx, nodeID, trigger)
	})
}

// validateNodeRule merges the stored global and node rows for trigger and
// checks the result, so a change is refused rather than leaving the
// evaluator a rule it cannot apply.
func validateNodeRule(ctx context.Context, q querier, nodeID string, trigger corenotification.Trigger) error {
	const op = "notification.validateNodeRule"
	specs, err := rulesWhere(ctx, q, `trigger = $1 AND (`+globalRule+` OR node_id = $2)`, string(trigger), nodeID)
	if err != nil {
		return errs.Wrap(err, errs.CodeUnavailable, "could not read the notification rules").WithOp(op)
	}
	var global, override *corenotification.RuleSpec
	for i := range specs {
		if specs[i].IsGlobal() {
			global = &specs[i]
		} else {
			override = &specs[i]
		}
	}
	if global == nil {
		return errs.New(errs.CodeFailedPrecondition, "trigger %q has no global rule to override", trigger).WithOp(op)
	}
	rule, err := corenotification.MergeRule(*global, override, nodeID)
	if err != nil {
		return errs.Wrap(err, errs.CodeInvalidArgument, "%s", errs.Message(err)).WithOp(op).
			WithDetail("field", "warn_threshold")
	}
	return rule.ValidateThresholds()
}

// ListGlobalRules returns every trigger's global rule row.
func (r *Repository) ListGlobalRules(ctx context.Context) ([]corenotification.RuleSpec, error) {
	const op = "notification.Repository.ListGlobalRules"
	specs, err := rulesWhere(ctx, r.pool, globalRule+` ORDER BY trigger`)
	if err != nil {
		return nil, errs.Wrap(err, errs.CodeUnavailable, "could not list the global rules").WithOp(op)
	}
	if specs == nil {
		specs = []corenotification.RuleSpec{}
	}
	return specs, nil
}

// SetGlobalThresholds sets a percent rule's global warn, crit and for
// values. Every node override must still produce a valid rule over the new
// values, or nothing changes.
func (r *Repository) SetGlobalThresholds(
	ctx context.Context, trigger corenotification.Trigger, t corenotification.Thresholds, updatedBy string,
) (corenotification.RuleSpec, error) {
	const op = "notification.Repository.SetGlobalThresholds"
	if err := corenotification.RequireThresholdTrigger(trigger); err != nil {
		return corenotification.RuleSpec{}, err
	}
	in := corenotification.ThresholdOverride{Warn: &t.Warn, Crit: &t.Crit, ForSeconds: &t.ForSeconds}
	if err := in.Validate(); err != nil {
		return corenotification.RuleSpec{}, err
	}

	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return corenotification.RuleSpec{}, errs.Wrap(err, errs.CodeUnavailable, "could not begin the rule update").WithOp(op)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if _, err := tx.Exec(ctx, lockRuleExclusive, string(trigger)); err != nil {
		return corenotification.RuleSpec{}, errs.Wrap(err, errs.CodeUnavailable, "could not lock the notification rule").WithOp(op)
	}
	globals, err := rulesWhere(ctx, tx, `trigger = $1 AND `+globalRule+` FOR UPDATE`, string(trigger))
	if err != nil {
		return corenotification.RuleSpec{}, errs.Wrap(err, errs.CodeUnavailable, "could not read the global rule").WithOp(op)
	}
	if len(globals) == 0 {
		return corenotification.RuleSpec{}, errs.New(errs.CodeNotFound, "trigger %q has no global rule", trigger).WithOp(op)
	}
	spec := globals[0]
	spec.WarnThreshold, spec.CritThreshold, spec.ForSeconds = &t.Warn, &t.Crit, &t.ForSeconds

	rule, err := corenotification.MergeRule(spec, nil, "")
	if err != nil {
		return corenotification.RuleSpec{}, err
	}
	if err := rule.ValidateThresholds(); err != nil {
		return corenotification.RuleSpec{}, err
	}
	overrides, err := rulesWhere(ctx, tx, `trigger = $1 AND `+overrideRule+` FOR UPDATE`, string(trigger))
	if err != nil {
		return corenotification.RuleSpec{}, errs.Wrap(err, errs.CodeUnavailable, "could not read the node overrides").WithOp(op)
	}
	for _, o := range overrides {
		merged, err := corenotification.MergeRule(spec, &o, o.NodeID)
		if err == nil {
			err = merged.ValidateThresholds()
		}
		if err != nil {
			return corenotification.RuleSpec{}, errs.Wrap(err, errs.CodeInvalidArgument,
				"the new default conflicts with the custom values on %s: %s", ruleScopeName(o), errs.Message(err)).WithOp(op)
		}
	}

	if err := tx.QueryRow(ctx, `
		UPDATE notification_rules SET warn_threshold = $2, crit_threshold = $3, for_seconds = $4,
			updated_at = now(), updated_by = $5
		WHERE trigger = $1 AND `+globalRule+`
		RETURNING updated_at, updated_by`,
		string(trigger), t.Warn, t.Crit, t.ForSeconds, updatedBy).Scan(&spec.UpdatedAt, &spec.UpdatedBy); err != nil {
		return corenotification.RuleSpec{}, errs.Wrap(err, errs.CodeUnavailable, "could not save the global rule").WithOp(op)
	}
	if err := tx.Commit(ctx); err != nil {
		return corenotification.RuleSpec{}, errs.Wrap(err, errs.CodeUnavailable, "could not save the global rule").WithOp(op)
	}
	return spec, nil
}
