package notification

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/hexane/atlas/internal/core/monitor"
	"github.com/hexane/atlas/internal/platform/errs"
	"github.com/hexane/atlas/internal/platform/id"
)

// TestFireDuration is how long a test fire stays firing before it recovers.
const TestFireDuration = 60 * time.Second

// TestFireEventPrefix starts the event id of every test fire delivery. Rows
// with it are hidden from the delivery log and deleted when their run ends.
const TestFireEventPrefix = "testfire-"

// testFireStaleAfter is when the sweep deletes a test fire row a run could
// not delete itself.
const testFireStaleAfter = TestFireDuration + 5*time.Minute

// TestFireType is one alert [TestFirer] can run.
type TestFireType string

// The test fire types: every firing [SampleType].
const (
	TestFireNodeDown            = TestFireType(SampleNodeDown)
	TestFireContainerExited     = TestFireType(SampleContainerExited)
	TestFireDiskHigh            = TestFireType(SampleDiskHigh)
	TestFireMemoryHigh          = TestFireType(SampleMemoryHigh)
	TestFireWebsiteDown         = TestFireType(SampleWebsiteDown)
	TestFireDatabaseDown        = TestFireType(SampleDatabaseDown)
	TestFireDatabaseLoginFailed = TestFireType(SampleDatabaseLoginFailed)
)

// TestFireTypes is every test fire type, in presentation order.
var TestFireTypes = []TestFireType{
	TestFireNodeDown, TestFireContainerExited, TestFireDiskHigh, TestFireMemoryHigh,
	TestFireWebsiteDown, TestFireDatabaseDown, TestFireDatabaseLoginFailed,
}

// ParseTestFireType validates a test fire type.
func ParseTestFireType(s string) (TestFireType, error) {
	for _, t := range TestFireTypes {
		if string(t) == s {
			return t, nil
		}
	}
	return "", errs.New(errs.CodeInvalidArgument, "unknown test fire type %q", s).
		WithOp("notification.ParseTestFireType").WithDetail("field", "type")
}

// The fixed, fake subjects of a test fire: TEST-NET-1 addresses and
// example.com names, never anything real.
const (
	TestFireNodeID       = "test-node"
	TestFireNodeAddress  = "192.0.2.10"
	TestFireContainer    = "test-container"
	TestFireMountpoint   = "/test-data"
	TestFireMonitorID    = "test-monitor"
	TestFireWebsiteName  = "Test website"
	TestFireWebsiteHost  = "test.example.com"
	TestFireDatabaseName = "Test database"
	TestFireDatabaseHost = "192.0.2.20:5432"
)

// ErrTestFireRunning refuses a test fire while another is running.
var ErrTestFireRunning = errs.New(errs.CodeAlreadyExists, "a test fire is already running; wait for it to recover")

// isTestFire reports whether a delivery belongs to a test fire.
func isTestFire(eventID string) bool { return strings.HasPrefix(eventID, TestFireEventPrefix) }

// markTestFire gives a test fire delivery its TEST marking and its fake
// subject's name and address, whoever sends it.
func markTestFire(d Delivery) Delivery {
	d.Synthetic = SyntheticTest
	switch d.Trigger.SubjectKind() {
	case SubjectMonitor:
		d.MonitorName, d.MonitorHost = TestFireWebsiteName, TestFireWebsiteHost
	case SubjectDatabase:
		d.MonitorName, d.MonitorHost = TestFireDatabaseName, TestFireDatabaseHost
	default:
		d.NodeName, d.NodeAddress = TestFireNodeID, TestFireNodeAddress
	}
	return d
}

// TestFireOutcome is a started test fire's firing card result.
type TestFireOutcome struct {
	SendTestOutcome
	// RecoversIn is how long until the Resolved card.
	RecoversIn time.Duration
}

// TestFirer runs a synthetic alert through the real evaluator state machine
// and the real delivery path, to one Teams channel only: it fires, and
// recovers [TestFireDuration] later with the real Resolved card.
//
// Its state lives only in memory, for one run, never in notification_state:
// it cannot appear anywhere alert state is read. Its two delivery rows are
// hidden from the delivery log and deleted when the run ends. A restart
// mid-run loses the run, so no Resolved card is sent, and [Engine.Run]
// deletes the rows it left.
type TestFirer struct {
	engine *Engine
	logger *slog.Logger
	now    func() time.Time
	after  func(time.Duration) <-chan time.Time

	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	busy   bool
	wg     sync.WaitGroup
}

func newTestFirer(engine *Engine, logger *slog.Logger, now func() time.Time, after func(time.Duration) <-chan time.Time) *TestFirer {
	if now == nil {
		now = time.Now
	}
	if after == nil {
		after = time.After
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &TestFirer{engine: engine, logger: logger, now: now, after: after, ctx: ctx, cancel: cancel}
}

// Stop ends a running test fire without its Resolved card, deletes its rows
// and waits for it.
func (f *TestFirer) Stop() {
	f.cancel()
	f.wg.Wait()
}

// Start fires a test alert of type t at the Teams channel channelID and
// returns once the firing card is sent; the Resolved card follows on its
// own. Only one test fire runs at a time.
func (f *TestFirer) Start(ctx context.Context, channelID string, t TestFireType) (TestFireOutcome, error) {
	const op = "notification.TestFirer.Start"
	channel, err := f.engine.channels.GetChannel(ctx, channelID)
	if err != nil {
		return TestFireOutcome{}, err
	}
	if channel.Type != ChannelTeams {
		return TestFireOutcome{}, errs.New(errs.CodeInvalidArgument, "a test fire can only be sent to a Teams channel").
			WithOp(op).WithDetail("field", "channel_id")
	}

	f.mu.Lock()
	if f.busy || f.ctx.Err() != nil {
		f.mu.Unlock()
		return TestFireOutcome{}, ErrTestFireRunning
	}
	f.busy = true
	f.wg.Add(1)
	f.mu.Unlock()

	run := newTestFireRun(f, channel, t)
	fired := run.fire(ctx)
	go run.finish(fired.Delivered)
	return TestFireOutcome{SendTestOutcome: fired, RecoversIn: TestFireDuration}, nil
}

// testFireRun is one test fire: an evaluator over memory only, whose
// notifier delivers to one channel.
type testFireRun struct {
	f       *TestFirer
	channel Channel
	typ     TestFireType
	prefix  string
	rules   ruleSet
	eval    *Evaluator
	states  *memoryStates

	mu       sync.Mutex
	outcomes []SendTestOutcome
	kinds    []Kind
	start    time.Time
}

func newTestFireRun(f *TestFirer, channel Channel, t TestFireType) *testFireRun {
	r := &testFireRun{f: f, channel: channel, typ: t, prefix: TestFireEventPrefix + id.New() + "-", states: newMemoryStates()}
	r.rules = newRuleSet([]RuleSpec{testFireRule(t.trigger())})
	r.eval = NewEvaluator(EvaluatorOptions{
		States: r.states, MonitorStates: r.states, Notifier: r, Logger: f.logger, Now: f.now,
	})
	return r
}

func (t TestFireType) trigger() Trigger {
	switch t {
	case TestFireNodeDown:
		return TriggerNodeDown
	case TestFireContainerExited:
		return TriggerContainerExit
	case TestFireDiskHigh:
		return TriggerDiskPct
	case TestFireMemoryHigh:
		return TriggerRAMPct
	case TestFireWebsiteDown:
		return TriggerWebsiteDown
	}
	return TriggerDatabaseDown
}

// testFireRule is a test fire's own rule: no hold either way, no cooldown,
// recovery sent. No stored rule, override or routing is read.
func testFireRule(trigger Trigger) RuleSpec {
	yes, zero, none := true, 0, 0.0
	s := RuleSpec{Trigger: trigger, Enabled: &yes, ForSeconds: &zero, RecoverySeconds: &zero, Hysteresis: &none,
		CooldownSeconds: &zero, SendRecovery: &yes, SubjectExcludes: []string{}}
	if trigger.UsesThresholds() {
		warn, crit := 80.0, 90.0
		s.WarnThreshold, s.CritThreshold = &warn, &crit
	}
	return s
}

// Notify implements [Notifier]: the run's notifications go to its one
// channel, through the engine's real enqueue, claim and send.
func (r *testFireRun) Notify(ctx context.Context, n Notification) error {
	n.EventID = r.prefix + string(n.Kind)
	out, err := r.f.engine.deliverOnly(ctx, n, r.channel)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.outcomes, r.kinds = append(r.outcomes, out), append(r.kinds, n.Kind)
	r.mu.Unlock()
	return nil
}

// step evaluates the run's subject, firing or not, until a notification of
// want is sent or the state machine needs no further tick.
func (r *testFireRun) step(ctx context.Context, firing bool, want Kind) SendTestOutcome {
	for range 3 {
		now := r.f.now().Truncate(time.Microsecond)
		r.evaluate(ctx, firing, now)
		r.mu.Lock()
		for i, k := range r.kinds {
			if k == want {
				out := r.outcomes[i]
				r.mu.Unlock()
				return out
			}
		}
		r.mu.Unlock()
	}
	return SendTestOutcome{Error: "the test alert did not " + map[bool]string{true: "fire", false: "recover"}[firing]}
}

// evaluate runs the real evaluator function for the run's type, with the
// subject down when firing and back to normal when not.
func (r *testFireRun) evaluate(ctx context.Context, firing bool, now time.Time) {
	e, nodeID := r.eval, TestFireNodeID
	if r.start.IsZero() {
		r.start = now
	}
	switch r.typ {
	case TestFireNodeDown:
		last := now
		if firing {
			last = now.Add(-NodeDownAfter - time.Minute)
		}
		e.evaluateNodeDown(ctx, r.rules, EvalNode{NodeID: nodeID, LastSeenAt: last}, now)
	case TestFireDiskHigh:
		value := 42.0
		if firing {
			value = 95.0
		}
		e.evaluateDisk(ctx, r.rules, nodeID, []MetricSample{{NodeID: nodeID, Labels: map[string]string{diskMountpointLabel: TestFireMountpoint}, Value: value, Time: now}}, now)
	case TestFireMemoryHigh:
		value := 40.0
		if firing {
			value = 92.0
		}
		e.evaluateRAM(ctx, r.rules, nodeID, value, now)
	case TestFireContainerExited:
		r.evaluateContainer(ctx, firing, now)
	case TestFireWebsiteDown:
		e.evaluateWebsiteDown(ctx, r.rules, r.monitor(firing, now), now)
	default:
		e.evaluateDatabaseDown(ctx, r.rules, r.monitor(firing, now), now)
	}
}

func (r *testFireRun) evaluateContainer(ctx context.Context, firing bool, now time.Time) {
	rule, err := r.rules.effective(TriggerContainerExit, TestFireNodeID)
	if err != nil {
		return
	}
	up := MetricSample{NodeID: TestFireNodeID, Labels: map[string]string{containerLabel: TestFireContainer}, Value: 1, Time: now}
	exitCodes := map[string]MetricSample{}
	if firing {
		current, found, _ := r.states.GetState(ctx, TriggerContainerExit, TestFireNodeID, TestFireContainer)
		if found && seenUp(current.Baseline) {
			up.Value = 0
			exitCodes[TestFireContainer] = MetricSample{NodeID: TestFireNodeID, Value: 137, Time: now}
		}
	}
	states := map[string]State{}
	if s, found, _ := r.states.GetState(ctx, TriggerContainerExit, TestFireNodeID, TestFireContainer); found {
		states[TestFireContainer] = s
	}
	t := workloadTrigger{
		trigger: TriggerContainerExit, severity: SeverityCritical, onChange: true,
		family: map[string]MetricSample{TestFireContainer: up},
		judge: func(subject string, up MetricSample, b map[string]any) verdict {
			return judgeContainerExit(subject, up, exitCodes, b)
		},
	}
	r.eval.evaluateTrigger(ctx, rule, t, TestFireNodeID, states, now)
}

// monitor is the run's fake website or database, down when firing.
func (r *testFireRun) monitor(firing bool, now time.Time) EvalMonitor {
	m := EvalMonitor{MonitorID: TestFireMonitorID, Active: true, Status: "up", StatusSince: now, LastCheckAt: &now, FreshFor: time.Hour}
	m.Database = r.typ != TestFireWebsiteDown
	if !m.Database {
		m.LastCheckAt = nil
	}
	if !firing {
		ok, ms := 200, 120
		if m.Database {
			m.LastResponseMS = &ms
		} else {
			m.LastStatusCode, m.LastResponseMS = &ok, &ms
		}
		return m
	}
	start := r.start
	m.Status, m.StatusSince, m.DownSince = monitorStatusDown, start, &start
	switch r.typ {
	case TestFireWebsiteDown:
		m.LastFailure = "timeout"
	case TestFireDatabaseDown:
		m.LastFailure, m.FailureText = string(monitor.FailureConnect), monitor.DatabaseFailureMessage(monitor.FailureConnect)
	case TestFireDatabaseLoginFailed:
		m.LastFailure, m.FailureText, m.FailureWarning = string(monitor.FailureAuth), monitor.DatabaseFailureMessage(monitor.FailureAuth), true
	}
	return m
}

// fire sends the firing card. A container is first seen running, as the
// evaluator needs before it can see one stop.
func (r *testFireRun) fire(ctx context.Context) SendTestOutcome {
	if r.typ == TestFireContainerExited {
		r.evaluate(ctx, false, r.f.now().Truncate(time.Microsecond))
	}
	return r.step(ctx, true, KindFiring)
}

// finish waits out the run, sends the Resolved card and deletes the run's
// rows. Stopped early, or when the firing card was not delivered, it sends
// nothing more but still deletes them.
func (r *testFireRun) finish(fired bool) {
	f := r.f
	defer func() {
		f.mu.Lock()
		f.busy = false
		f.mu.Unlock()
		f.wg.Done()
	}()
	if fired {
		select {
		case <-f.after(TestFireDuration):
			ctx, cancel := context.WithTimeout(f.ctx, testSendTimeout)
			if out := r.step(ctx, false, KindRecovered); !out.Delivered {
				f.logger.WarnContext(ctx, "test fire recovery not delivered", slog.String("error", out.Error))
			}
			cancel()
		case <-f.ctx.Done():
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), testSendTimeout)
	defer cancel()
	if _, err := f.engine.deliveries.DeleteTestFireDeliveries(ctx, r.prefix, f.now().Add(time.Hour)); err != nil {
		f.logger.ErrorContext(ctx, "could not delete a test fire's deliveries", slog.String("error", err.Error()))
	}
}

// testSendTimeout bounds one test fire step.
const testSendTimeout = DefaultSendTimeout + 5*time.Second

// deliverOnly enqueues n for channel alone and sends it at once through the
// normal claim and send, like [Engine.SendTest]. No routing, severity filter
// or other channel is consulted.
func (e *Engine) deliverOnly(ctx context.Context, n Notification, channel Channel) (SendTestOutcome, error) {
	if _, err := e.deliveries.Enqueue(ctx, n, []Channel{channel}); err != nil {
		return SendTestOutcome{}, err
	}
	d, found, err := e.deliveries.ClaimByEvent(ctx, n.EventID, channel.ID, time.Now().Add(e.lease))
	if err != nil {
		return SendTestOutcome{}, err
	}
	if !found {
		// The dispatcher claimed it first; it sends it, marked the same way.
		return SendTestOutcome{Delivered: true}, nil
	}
	exhaust := func(ctx context.Context, d Delivery, sendErr error) {
		e.exhaust(ctx, d, errors.New(SendErrorCategory(sendErr)))
	}
	if sendErr := e.send(ctx, channel, d, exhaust); sendErr != nil {
		return SendTestOutcome{Error: SendErrorCategory(sendErr)}, nil
	}
	return SendTestOutcome{Delivered: true}, nil
}

// cleanTestFires deletes test fire rows: every one at startup, when no run
// can be alive, else those a run should long since have deleted.
func (e *Engine) cleanTestFires(ctx context.Context, createdBefore time.Time) {
	n, err := e.deliveries.DeleteTestFireDeliveries(ctx, TestFireEventPrefix, createdBefore)
	if err != nil {
		e.logger.ErrorContext(ctx, "could not delete leftover test fire deliveries", slog.String("error", err.Error()))
		return
	}
	if n > 0 {
		e.logger.InfoContext(ctx, "deleted leftover test fire deliveries", slog.Int64("deleted", n))
	}
}

// memoryStates is a test fire's alert state: one run's, in memory only.
type memoryStates struct {
	mu     sync.Mutex
	states map[[4]string]State
}

func newMemoryStates() *memoryStates { return &memoryStates{states: map[[4]string]State{}} }

func memoryStateKey(s State) [4]string {
	return [4]string{string(s.Trigger), s.NodeID, s.MonitorID, s.Subject}
}

func (m *memoryStates) get(key [4]string) (State, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s, ok := m.states[key]
	return s, ok, nil
}

func (m *memoryStates) GetState(_ context.Context, trigger Trigger, nodeID, subject string) (State, bool, error) {
	return m.get([4]string{string(trigger), nodeID, "", subject})
}

func (m *memoryStates) GetMonitorState(_ context.Context, trigger Trigger, monitorID, subject string) (State, bool, error) {
	return m.get([4]string{string(trigger), "", monitorID, subject})
}

func (m *memoryStates) UpsertState(_ context.Context, s State) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.states[memoryStateKey(s)] = s
	return nil
}

func (m *memoryStates) BeginPending(_ context.Context, s State) (State, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, ok := m.states[memoryStateKey(s)]; ok && cur.State != StateOK {
		return cur, nil
	}
	m.states[memoryStateKey(s)] = s
	return s, nil
}

func (m *memoryStates) DeleteState(_ context.Context, trigger Trigger, nodeID, subject string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.states, [4]string{string(trigger), nodeID, "", subject})
	return nil
}

func (m *memoryStates) list(match func(State) bool) []State {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []State
	for _, s := range m.states {
		if match(s) {
			out = append(out, s)
		}
	}
	return out
}

func (m *memoryStates) ListActiveStates(context.Context) ([]State, error) {
	return m.list(func(s State) bool { return s.State != StateOK }), nil
}

func (m *memoryStates) ListActiveMonitorStates(context.Context) ([]State, error) {
	return m.list(func(s State) bool { return s.State != StateOK && s.MonitorID != "" }), nil
}

func (m *memoryStates) ListNodeStates(_ context.Context, nodeID string, triggers ...Trigger) ([]State, error) {
	return m.list(func(s State) bool {
		if s.NodeID != nodeID {
			return false
		}
		for _, t := range triggers {
			if s.Trigger == t {
				return true
			}
		}
		return len(triggers) == 0
	}), nil
}

func (m *memoryStates) EndMuteAfterExpiry(context.Context, string, time.Time) (bool, error) {
	return false, nil
}
func (m *memoryStates) ResetMonitorStates(context.Context, string) error { return nil }
func (m *memoryStates) EndMonitorMuteAfterExpiry(context.Context, string, time.Time) (bool, error) {
	return false, nil
}

var (
	_ StateStore        = (*memoryStates)(nil)
	_ MonitorStateStore = (*memoryStates)(nil)
	_ Notifier          = (*testFireRun)(nil)
)
