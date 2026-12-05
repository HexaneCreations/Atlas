//go:build integration

package notification_test

import (
	"context"
	"testing"

	corenotification "github.com/hexane/atlas/internal/core/notification"
	"github.com/hexane/atlas/internal/platform/errs"
)

func f64(v float64) *float64 { return &v }

func ramThresholds(t *testing.T, rules []corenotification.NodeRule) *corenotification.EffectiveThresholds {
	t.Helper()
	for _, r := range rules {
		if r.Key == corenotification.TriggerRAMPct {
			return r.Thresholds
		}
	}
	t.Fatal("no ram_pct rule")
	return nil
}

func TestNodeThresholdOverrideSaveResetAndGlobalUpdate(t *testing.T) {
	repo, pool := newRepository(t)
	ctx := context.Background()
	seedNode(t, pool, "node-1")
	seedNode(t, pool, "node-2")
	ram := corenotification.TriggerRAMPct

	// Seeded defaults: 85 / 95 / 300s, all inherited.
	rules, err := repo.ListNodeRules(ctx, "node-1")
	if err != nil {
		t.Fatal(err)
	}
	if th := ramThresholds(t, rules); th.Warn != 85 || th.Crit != 95 || th.ForSeconds != 300 || th.WarnSource != corenotification.SourceGlobal {
		t.Fatalf("defaults = %+v", th)
	}

	// Custom warn only: crit and for keep inheriting (NULL columns).
	if _, err := repo.SetNodeRuleEnabled(ctx, "node-1", ram, false, "alice"); err != nil {
		t.Fatal(err)
	}
	rule, err := repo.SetNodeRuleThresholds(ctx, "node-1", ram, nil,
		corenotification.ThresholdOverride{Warn: f64(70)}, "bob")
	if err != nil {
		t.Fatalf("SetNodeRuleThresholds: %v", err)
	}
	if th := rule.Thresholds; th.Warn != 70 || th.WarnSource != corenotification.SourceNode ||
		th.Crit != 95 || th.CritSource != corenotification.SourceGlobal || rule.Enabled {
		t.Fatalf("after save: %+v enabled=%v", th, rule.Enabled)
	}
	effective, err := repo.EffectiveRule(ctx, ram, "node-1")
	if err != nil || *effective.WarnThreshold != 70 || *effective.CritThreshold != 95 || effective.ForSeconds != 300 {
		t.Fatalf("EffectiveRule = %+v, %v", effective, err)
	}
	var crit *float64
	var updatedBy string
	if err := pool.QueryRow(ctx, `SELECT crit_threshold, updated_by FROM notification_rules WHERE trigger = 'ram_pct' AND node_id = 'node-1'`).
		Scan(&crit, &updatedBy); err != nil {
		t.Fatal(err)
	}
	if crit != nil || updatedBy != "bob" {
		t.Errorf("stored crit = %v, updated_by = %q; want NULL and bob", crit, updatedBy)
	}
	if eff, _ := repo.EffectiveRule(ctx, ram, "node-2"); *eff.WarnThreshold != 85 {
		t.Errorf("node-2 picked up node-1's override: %v", *eff.WarnThreshold)
	}

	// A change that makes the effective rule invalid is refused whole.
	if _, err := repo.SetNodeRuleThresholds(ctx, "node-1", ram, nil,
		corenotification.ThresholdOverride{Warn: f64(97)}, "bob"); !errs.HasCode(err, errs.CodeInvalidArgument) {
		t.Fatalf("warn above the inherited crit: err = %v, want invalid_argument", err)
	}
	if eff, _ := repo.EffectiveRule(ctx, ram, "node-1"); *eff.WarnThreshold != 70 {
		t.Errorf("a refused change was stored: warn = %v", *eff.WarnThreshold)
	}
	if _, err := repo.SetNodeRuleThresholds(ctx, "node-1", corenotification.TriggerNodeDown, nil,
		corenotification.ThresholdOverride{Warn: f64(50)}, "bob"); !errs.HasCode(err, errs.CodeInvalidArgument) {
		t.Fatalf("node_down thresholds: err = %v, want invalid_argument", err)
	}

	// The global update is checked against node-1's custom warn of 70.
	if _, err := repo.SetGlobalThresholds(ctx, ram, corenotification.Thresholds{Warn: 60, Crit: 65, ForSeconds: 120}, "carol"); !errs.HasCode(err, errs.CodeInvalidArgument) {
		t.Fatalf("global crit below node-1's warn: err = %v, want invalid_argument", err)
	}
	spec, err := repo.SetGlobalThresholds(ctx, ram, corenotification.Thresholds{Warn: 80, Crit: 90, ForSeconds: 120}, "carol")
	if err != nil {
		t.Fatalf("SetGlobalThresholds: %v", err)
	}
	if spec.UpdatedBy != "carol" || spec.UpdatedAt.IsZero() {
		t.Errorf("updated_by/at = %q %v", spec.UpdatedBy, spec.UpdatedAt)
	}
	if eff, _ := repo.EffectiveRule(ctx, ram, "node-2"); *eff.WarnThreshold != 80 || *eff.CritThreshold != 90 || eff.ForSeconds != 120 {
		t.Errorf("node-2 after the global update: %+v", eff)
	}
	if eff, _ := repo.EffectiveRule(ctx, ram, "node-1"); *eff.WarnThreshold != 70 || *eff.CritThreshold != 90 {
		t.Errorf("node-1 after the global update: %+v", eff)
	}
	globals, err := repo.ListGlobalRules(ctx)
	if err != nil || len(globals) != len(corenotification.Catalog) {
		t.Fatalf("ListGlobalRules = %d rows, %v", len(globals), err)
	}

	// Resetting the thresholds keeps the enabled override; resetting that
	// too removes the row.
	rule, err = repo.ClearNodeRuleThresholds(ctx, "node-1", ram, "dave")
	if err != nil {
		t.Fatal(err)
	}
	if th := rule.Thresholds; th.WarnSource != corenotification.SourceGlobal || th.Warn != 80 || rule.Enabled || rule.Source != corenotification.SourceNode {
		t.Fatalf("after threshold reset: %+v enabled=%v source=%v", th, rule.Enabled, rule.Source)
	}
	if _, err := repo.ClearNodeRuleEnabled(ctx, "node-1", ram, "dave"); err != nil {
		t.Fatal(err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM notification_rules WHERE trigger = 'ram_pct' AND node_id = 'node-1'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("override rows after both resets = %d, want 0", rows)
	}

	// Thresholds alone, then reset: the row goes away with them.
	if _, err := repo.SetNodeRuleThresholds(ctx, "node-2", ram, nil, corenotification.ThresholdOverride{Crit: f64(99)}, "erin"); err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ClearNodeRuleThresholds(ctx, "node-2", ram, "erin"); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM notification_rules WHERE trigger = 'ram_pct' AND node_id = 'node-2'`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Errorf("node-2 override rows after reset = %d, want 0", rows)
	}
	if _, err := repo.ClearNodeRuleThresholds(ctx, "nope", ram, "erin"); !errs.HasCode(err, errs.CodeNotFound) {
		t.Errorf("unknown node: err = %v, want not_found", err)
	}
}
