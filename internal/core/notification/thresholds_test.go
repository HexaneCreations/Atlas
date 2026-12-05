package notification

import (
	"context"
	"testing"
	"time"

	"github.com/hexane/atlas/internal/platform/errs"
)

func f64(v float64) *float64 { return &v }
func intp(v int) *int        { return &v }

func TestThresholdOverrideValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		in    ThresholdOverride
		field string // "" when valid
	}{
		{"all inherit", ThresholdOverride{}, ""},
		{"full", ThresholdOverride{Warn: f64(80), Crit: f64(90), ForSeconds: intp(600)}, ""},
		{"warn equals crit", ThresholdOverride{Warn: f64(90), Crit: f64(90)}, ""},
		{"crit at 100", ThresholdOverride{Crit: f64(100)}, ""},
		{"for zero", ThresholdOverride{ForSeconds: intp(0)}, ""},
		{"for a day", ThresholdOverride{ForSeconds: intp(86400)}, ""},
		{"warn zero", ThresholdOverride{Warn: f64(0)}, "warn_threshold"},
		{"warn negative", ThresholdOverride{Warn: f64(-1)}, "warn_threshold"},
		{"crit above 100", ThresholdOverride{Crit: f64(100.5)}, "crit_threshold"},
		{"warn above crit", ThresholdOverride{Warn: f64(95), Crit: f64(90)}, "warn_threshold"},
		{"for negative", ThresholdOverride{ForSeconds: intp(-1)}, "for_seconds"},
		{"for over a day", ThresholdOverride{ForSeconds: intp(86401)}, "for_seconds"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := tt.in.Validate()
			if tt.field == "" {
				if err != nil {
					t.Fatalf("Validate() = %v, want nil", err)
				}
				return
			}
			if !errs.HasCode(err, errs.CodeInvalidArgument) || errs.Details(err)["field"] != tt.field {
				t.Fatalf("Validate() = %v (details %v), want invalid_argument on %s", err, errs.Details(err), tt.field)
			}
		})
	}
}

func TestRuleValidateThresholdsKeepsWarnAboveHysteresis(t *testing.T) {
	t.Parallel()

	rule := Rule{Trigger: TriggerRAMPct, WarnThreshold: f64(5), CritThreshold: f64(90), ForSeconds: 300, Hysteresis: 5}
	if err := rule.ValidateThresholds(); !errs.HasCode(err, errs.CodeInvalidArgument) {
		t.Fatalf("warn equal to hysteresis: err = %v, want invalid_argument", err)
	}
	rule.WarnThreshold = f64(5.5)
	if err := rule.ValidateThresholds(); err != nil {
		t.Fatalf("warn above hysteresis: err = %v", err)
	}
	if err := (Rule{Trigger: TriggerNodeDown, Hysteresis: 50}).ValidateThresholds(); err != nil {
		t.Fatalf("a rule without thresholds is not checked: err = %v", err)
	}
}

func globalPercentSpec(trigger Trigger) RuleSpec {
	yes, zero := true, 0
	return RuleSpec{
		Trigger: trigger, Enabled: &yes, WarnThreshold: f64(85), CritThreshold: f64(95), ForSeconds: intp(300),
		RecoverySeconds: &zero, Hysteresis: f64(5), CooldownSeconds: &zero, SendRecovery: &yes, SubjectExcludes: []string{},
	}
}

func ruleFor(t *testing.T, rules []NodeRule, key Trigger) NodeRule {
	t.Helper()
	for _, r := range rules {
		if r.Key == key {
			return r
		}
	}
	t.Fatalf("no rule %q", key)
	return NodeRule{}
}

func TestNodeRulesResolveThresholdsPerField(t *testing.T) {
	t.Parallel()

	specs := []RuleSpec{
		globalPercentSpec(TriggerRAMPct), globalPercentSpec(TriggerDiskPct),
		// A NULL field in an override inherits; only warn is custom here.
		{Trigger: TriggerRAMPct, NodeID: "n1", WarnThreshold: f64(70)},
		{Trigger: TriggerRAMPct, NodeID: "n2", CritThreshold: f64(99), ForSeconds: intp(60)},
	}

	ram := ruleFor(t, NodeRules(specs, "n1"), TriggerRAMPct).Thresholds
	if ram == nil || ram.Warn != 70 || ram.WarnSource != SourceNode || ram.Crit != 95 || ram.CritSource != SourceGlobal ||
		ram.ForSeconds != 300 || ram.ForSource != SourceGlobal || ram.Hysteresis != 5 {
		t.Errorf("n1 ram thresholds = %+v", ram)
	}
	ram2 := ruleFor(t, NodeRules(specs, "n2"), TriggerRAMPct).Thresholds
	if ram2.Warn != 85 || ram2.WarnSource != SourceGlobal || ram2.Crit != 99 || ram2.CritSource != SourceNode || ram2.ForSource != SourceNode {
		t.Errorf("n2 ram thresholds = %+v", ram2)
	}
	disk := ruleFor(t, NodeRules(specs, "n1"), TriggerDiskPct).Thresholds
	if disk == nil || disk.WarnSource != SourceGlobal || disk.CritSource != SourceGlobal || disk.ForSource != SourceGlobal {
		t.Errorf("disk thresholds = %+v, want all inherited", disk)
	}
	if ruleFor(t, NodeRules(specs, "n1"), TriggerNodeDown).Thresholds != nil {
		t.Error("node_down carries thresholds")
	}
}

// Rules are read from the store on every tick, so a saved threshold applies
// at the next evaluation without a restart.
func TestEvaluatorReadsRulesEveryTick(t *testing.T) {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := newHarness(t, []EvalNode{{NodeID: "n1", LastSeenAt: start}}, "")
	h.metrics.set(MetricRAMUsage, []MetricSample{ramSample("n1", 80, h.clock.now())})

	h.eval.EvaluateOnce(context.Background())
	if s, found, _ := h.states.GetState(context.Background(), TriggerRAMPct, "n1", ""); found && s.State != StateOK {
		t.Fatalf("80%% against the default 85%% warning: state = %v, want ok", s.State)
	}

	h.rules.mu.Lock()
	h.rules.overrides = append(h.rules.overrides, RuleSpec{Trigger: TriggerRAMPct, NodeID: "n1", WarnThreshold: f64(75)})
	h.rules.mu.Unlock()
	h.clock.advance(time.Second)
	h.metrics.set(MetricRAMUsage, []MetricSample{ramSample("n1", 80, h.clock.now())})
	h.eval.EvaluateOnce(context.Background())

	s, found, _ := h.states.GetState(context.Background(), TriggerRAMPct, "n1", "")
	if !found || s.State != StatePending {
		t.Fatalf("after lowering the warning to 75%%: state = %+v, want pending", s)
	}
	if h.rules.lists != 2 {
		t.Errorf("ListRules called %d times over 2 ticks, want 2", h.rules.lists)
	}
}
