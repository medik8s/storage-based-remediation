package blockpernode

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"

	"github.com/medik8s/storage-based-remediation/v5/internal/bootunit"
	"github.com/medik8s/storage-based-remediation/v5/internal/budget"
)

const (
	testRebootConfigUID = "config-uid"
	testRebootBootID    = rejoinTestCurrentBoot
	testRebootNodeUID   = "node-uid"
)

type fakeRebootJournal struct {
	budgetState      *budget.State
	budgetReadErr    error
	budgetWriteErr   error
	arming           *bootunit.ArmingState
	armingReadErr    error
	armingWriteErr   error
	armingWriteCalls int
}

func (j *fakeRebootJournal) ReadBudgetState(context.Context) (*budget.State, error) {
	return j.budgetState, j.budgetReadErr
}

func (j *fakeRebootJournal) WriteBudgetState(
	_ context.Context,
	mutate func(*budget.State) (*budget.State, error),
) error {
	if j.budgetWriteErr != nil {
		return j.budgetWriteErr
	}
	next, err := mutate(j.budgetState)
	if err != nil {
		return err
	}
	j.budgetState = next
	return nil
}

func (j *fakeRebootJournal) ReadArmingState(context.Context) (*bootunit.ArmingState, error) {
	return j.arming, j.armingReadErr
}

func (j *fakeRebootJournal) WriteArmingState(_ context.Context, arming *bootunit.ArmingState) error {
	if j.armingWriteErr != nil {
		return j.armingWriteErr
	}
	j.armingWriteCalls++
	copy := *arming
	j.arming = &copy
	return nil
}

type managerCallbacks struct {
	stop, committed, reboot int
}

func newTestRebootManager(j RebootJournal) (*RebootManager, *managerCallbacks) {
	callbacks := &managerCallbacks{}
	return &RebootManager{
		Journal: j, NodeUID: testRebootNodeUID, ConfigUID: testRebootConfigUID,
		BootID: func() string { return testRebootBootID },
		Now:    func() time.Time { return time.Unix(1000, 0) },
		Log:    logr.Discard(),
		NewIncident: func() (string, error) {
			return "incident-1", nil
		},
		NewEpoch:    func() (string, error) { return "local-epoch-1", nil },
		StopFeeding: func() { callbacks.stop++ },
		OnCommitted: func() { callbacks.committed++ },
		Reboot:      func(string) { callbacks.reboot++ },
	}, callbacks
}

func TestRebootManagerCommitIsDurableAndLatched(t *testing.T) {
	journal := &fakeRebootJournal{}
	manager, callbacks := newTestRebootManager(journal)
	ctx := context.Background()
	if err := manager.Load(ctx); err != nil {
		t.Fatal(err)
	}
	if decision := manager.Decide(true, true, true); decision != DecisionReset {
		t.Fatalf("decision = %s, want Reset", decision)
	}
	if err := manager.Commit(ctx, "test"); err != nil {
		t.Fatal(err)
	}
	if journal.arming == nil || journal.arming.Phase != bootunit.PhaseArmed ||
		journal.arming.BeforeBootID != testRebootBootID || journal.arming.Source != bootunit.SourceAutonomous {
		t.Fatalf("arming = %+v", journal.arming)
	}
	if journal.budgetState == nil || journal.budgetState.CurrentEpoch == nil ||
		!journal.budgetState.CurrentEpoch.AutonomousCharged {
		t.Fatalf("budget = %+v", journal.budgetState)
	}
	if callbacks.stop != 1 || callbacks.committed != 1 || callbacks.reboot != 1 {
		t.Fatalf("callbacks = %+v", callbacks)
	}
	if !manager.Committed() || manager.Decide(true, true, true) != DecisionNoop {
		t.Fatalf("manager did not latch commitment")
	}
	if err := manager.Commit(ctx, "again"); err != nil {
		t.Fatal(err)
	}
	if journal.armingWriteCalls != 1 || callbacks.reboot != 1 {
		t.Fatalf("second commit wrote again: calls=%d reboot=%d", journal.armingWriteCalls, callbacks.reboot)
	}
}

func TestRebootManagerDecisionTable(t *testing.T) {
	journal := &fakeRebootJournal{}
	manager, _ := newTestRebootManager(journal)
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name                   string
		storage, api, combined bool
		detectOnly             bool
		want                   RebootDecision
	}{
		{"API loss alone", false, true, false, false, DecisionFeed},
		{"storage loss alone", true, false, false, false, DecisionFeed},
		{"inside combined grace", true, true, false, false, DecisionFeed},
		{"detect only", true, true, true, true, DecisionReport},
		{"combined expired", true, true, true, false, DecisionReset},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager.DetectOnly = tc.detectOnly
			if got := manager.Decide(tc.storage, tc.api, tc.combined); got != tc.want {
				t.Fatalf("decision = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRebootManagerBudgetExhausted(t *testing.T) {
	journal := &fakeRebootJournal{budgetState: &budget.State{
		SchemaVersion: 1, HistoryKnown: true,
		CurrentEpoch: &budget.Epoch{ID: "epoch", AutonomousCharged: true},
	}}
	manager, callbacks := newTestRebootManager(journal)
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if decision := manager.Decide(true, true, true); decision != DecisionReport {
		t.Fatalf("decision = %s, want Report", decision)
	}
	if manager.ReportReason() != budget.ReasonBudgetExhausted {
		t.Fatalf("exhausted reason = %q", manager.ReportReason())
	}
	if callbacks.stop != 0 || callbacks.reboot != 0 {
		t.Fatalf("exhausted budget acted: %+v", callbacks)
	}
}

// Design §5.6 decision table: the agent reboots even if the autonomous
// decision write fails. A failed arming write degrades the next boot's
// evidence but never blocks a permitted reset.
func TestRebootManagerCommitsWhenArmingWriteFails(t *testing.T) {
	journal := &fakeRebootJournal{armingWriteErr: errors.New("journal unavailable")}
	manager, callbacks := newTestRebootManager(journal)
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Commit(context.Background(), "test"); err != nil {
		t.Fatalf("a failed decision write must not block the permitted reset: %v", err)
	}
	if !manager.Committed() || callbacks.stop != 1 || callbacks.reboot != 1 || callbacks.committed != 1 {
		t.Fatalf("commit with a failed write did not complete: committed=%v callbacks=%+v", manager.Committed(), callbacks)
	}
	// The budget charge still happened: the attempt is consumed even though
	// its durable record could not be written.
	if journal.budgetState == nil || journal.budgetState.CurrentEpoch == nil ||
		!journal.budgetState.CurrentEpoch.AutonomousCharged {
		t.Fatalf("budget = %+v, want a charged attempt", journal.budgetState)
	}
}

func TestRebootManagerResumesCurrentBootDecision(t *testing.T) {
	journal := &fakeRebootJournal{arming: &bootunit.ArmingState{
		Version: 1, Phase: bootunit.PhaseArmed, NodeUID: testRebootNodeUID,
		BeforeBootID: testRebootBootID, IncidentID: "incident",
	}}
	manager, callbacks := newTestRebootManager(journal)
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !manager.Committed() || callbacks.stop != 1 || callbacks.committed != 1 || callbacks.reboot != 0 {
		t.Fatalf("resume committed=%v callbacks=%+v", manager.Committed(), callbacks)
	}
}

func TestRebootManagerIgnoresEarlierBootOrForeignDecision(t *testing.T) {
	cases := []struct {
		name   string
		arming *bootunit.ArmingState
	}{
		{"earlier boot", &bootunit.ArmingState{
			Version: 1, Phase: bootunit.PhaseArmed, NodeUID: testRebootNodeUID, BeforeBootID: rejoinTestPriorBoot,
		}},
		{"foreign node", &bootunit.ArmingState{
			Version: 1, Phase: bootunit.PhaseArmed, NodeUID: "other", BeforeBootID: testRebootBootID,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			journal := &fakeRebootJournal{arming: tc.arming}
			manager, callbacks := newTestRebootManager(journal)
			if err := manager.Load(context.Background()); err != nil {
				t.Fatal(err)
			}
			if manager.Committed() || callbacks.stop != 0 {
				t.Fatalf("resumed unrelated decision: %+v", callbacks)
			}
		})
	}
}

func TestRebootManagerUnknownHistoryPermits(t *testing.T) {
	journal := &fakeRebootJournal{budgetReadErr: errors.New("corrupt journal")}
	manager, _ := newTestRebootManager(journal)
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !manager.HistoryUnknown() {
		t.Fatal("expected unknown history")
	}
	if decision := manager.Decide(true, true, true); decision != DecisionReset {
		t.Fatalf("decision = %s, want Reset with unknown history", decision)
	}
}

// The resumed decision carries its recorded arming state so the caller can
// report the incident ID and source.
func TestRebootManagerOnResumedReceivesArmingState(t *testing.T) {
	journal := &fakeRebootJournal{arming: &bootunit.ArmingState{
		Version: 1, Phase: bootunit.PhaseArmed, NodeUID: testRebootNodeUID,
		IncidentID: "incident-707", BeforeBootID: testRebootBootID, Source: bootunit.SourceAutonomous,
	}}
	manager, _ := newTestRebootManager(journal)
	var resumed *bootunit.ArmingState
	manager.OnResumed = func(a *bootunit.ArmingState) { resumed = a }

	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}

	if !manager.Committed() {
		t.Fatal("a decision recorded in the running boot must latch the manager")
	}
	if resumed == nil || resumed.IncidentID != "incident-707" || resumed.Source != bootunit.SourceAutonomous {
		t.Fatalf("OnResumed received %+v, want the recorded arming state", resumed)
	}
}

// Committing without a readable host boot ID must be refused: an invented ID
// would poison the resume comparison at the next start (design 5.7).
func TestRebootManagerRefusesCommitWithoutBootID(t *testing.T) {
	journal := &fakeRebootJournal{}
	manager, callbacks := newTestRebootManager(journal)
	manager.BootID = func() string { return "" }
	manager.CreateFlag = func() error { return nil }

	if err := manager.Commit(context.Background(), "test"); err == nil {
		t.Fatal("commit without a boot ID must fail")
	}
	if manager.Committed() || callbacks.reboot != 0 || journal.armingWriteCalls != 0 {
		t.Fatalf("unbooted commit latched or wrote: committed=%t reboots=%d writes=%d",
			manager.Committed(), callbacks.reboot, journal.armingWriteCalls)
	}
}

// A failed boot-unit gate write must refuse the protected reset: without the
// flag the pre-kubelet unit skips the next boot and the Node would come back
// unprotected. The refusal happens BEFORE the budget charge, so the outage
// keeps its one attempt and the decision loop retries the gate with nothing
// consumed.
func TestRebootManagerRefusesCommitWhenGateFails(t *testing.T) {
	journal := &fakeRebootJournal{}
	manager, callbacks := newTestRebootManager(journal)
	manager.CreateFlag = func() error { return errors.New("state dir read-only") }

	err := manager.Commit(context.Background(), "test")

	if err == nil {
		t.Fatal("commit with a failed gate write must be refused")
	}
	if manager.Committed() || callbacks.reboot != 0 || callbacks.stop != 0 {
		t.Fatalf("refused commit must not latch or stop feeding: committed=%t reboots=%d stop=%d",
			manager.Committed(), callbacks.reboot, callbacks.stop)
	}
	// Nothing was charged and nothing recorded: the refusal is fully
	// retryable through the decision loop.
	if journal.budgetState != nil || journal.arming != nil {
		t.Fatalf("refused commit charged or recorded: budget=%+v arming=%+v", journal.budgetState, journal.arming)
	}
	if decision := manager.Decide(true, true, true); decision != DecisionReset {
		t.Fatalf("decision after the gate refusal = %s, want Reset to retry with an unconsumed budget", decision)
	}
	// A retry that can create the gate completes the commitment.
	manager.CreateFlag = func() error { return nil }
	if err := manager.Commit(context.Background(), "test"); err != nil {
		t.Fatal(err)
	}
	if !manager.Committed() || callbacks.reboot != 1 {
		t.Fatal("the retried commit must complete the reset")
	}
}

// A disabled reset (detect-only or none reboot method) reports
// ResetDisabled, not BudgetExhausted: the budget never denied the attempt.
func TestRebootManagerReportReasonDistinguishesDisabledFromExhausted(t *testing.T) {
	journal := &fakeRebootJournal{}
	manager, _ := newTestRebootManager(journal)
	manager.DetectOnly = true

	if got := manager.ReportReason(); got != budget.ReasonReportDetectOnly {
		t.Fatalf("detect-only refusal = %q, want %q", got, budget.ReasonReportDetectOnly)
	}

	exhausted := &budget.State{SchemaVersion: budget.SchemaVersion, HistoryKnown: true, CurrentEpoch: &budget.Epoch{
		ID: "e", AutonomousCharged: true,
	}, Attempts: []budget.Attempt{{
		ID: "i", EpochID: "e", Kind: budget.KindAutonomous, NodeUID: testRebootNodeUID,
		ConfigUID: testRebootConfigUID, BootID: testRebootBootID, TS: time.Unix(1, 0),
	}}}
	journal2 := &fakeRebootJournal{budgetState: exhausted}
	manager2, _ := newTestRebootManager(journal2)
	if err := manager2.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := manager2.ReportReason(); got != budget.ReasonBudgetExhausted {
		t.Fatalf("budget refusal = %q, want %q", got, budget.ReasonBudgetExhausted)
	}
}

// A transient arming-state read failure is retried at Load before the
// startup gives up and reports an unresolved state.
func TestRebootManagerRetriesTransientArmingRead(t *testing.T) {
	journal := &fakeRebootJournal{}
	journal.armingReadErr = errors.New("transient")
	var reads int
	inner := &countingArmingJournal{delegate: journal}
	reads = 0
	_ = reads
	manager, _ := newTestRebootManager(inner)
	inner.onRead = func(j *countingArmingJournal) {
		reads++
		if reads >= 2 {
			j.delegate.armingReadErr = nil
			j.delegate.arming = &bootunit.ArmingState{
				Version: 1, Phase: bootunit.PhaseArmed, NodeUID: testRebootNodeUID,
				IncidentID: "incident-2", BeforeBootID: testRebootBootID, Source: bootunit.SourceAutonomous,
			}
		}
	}
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !manager.Committed() {
		t.Fatal("the retried read recovered the same-boot decision and must resume it")
	}
}

// Commit reads the host boot ID once: the budget attempt and the arming
// record must carry the same verified ID, never a mix of one successful and
// one later-failing read.
func TestRebootManagerCommitReadsBootIDOnce(t *testing.T) {
	journal := &fakeRebootJournal{}
	manager, callbacks := newTestRebootManager(journal)
	reads := 0
	manager.BootID = func() string {
		reads++
		if reads == 1 {
			return testRebootBootID
		}
		return ""
	}
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Commit(context.Background(), "test"); err != nil {
		t.Fatal(err)
	}
	if reads != 1 {
		t.Fatalf("boot ID reads = %d, want exactly one read reused for every record", reads)
	}
	if journal.arming == nil || journal.arming.BeforeBootID != testRebootBootID {
		t.Fatalf("arming = %+v, want the once-read boot ID", journal.arming)
	}
	if len(journal.budgetState.Attempts) != 1 || journal.budgetState.Attempts[0].BootID != testRebootBootID {
		t.Fatalf("budget attempts = %+v, want the once-read boot ID", journal.budgetState.Attempts)
	}
	if callbacks.reboot != 1 {
		t.Fatalf("reboots = %d, want the committed reset", callbacks.reboot)
	}
}

// When every Load arming read fails, the startup state stays unresolved and
// the manager continues on fresh observations (design §5.7 line 637): an
// unreadable record is never invented into a resume, and the unknown
// history, after the fresh failure checks, permits a reset again
// (design §5.6 line 585).
func TestRebootManagerUnresolvedArmingReadContinuesFresh(t *testing.T) {
	journal := &fakeRebootJournal{
		armingReadErr: errors.New("journal unreadable"),
		budgetReadErr: errors.New("journal unreadable"),
	}
	manager, callbacks := newTestRebootManager(journal)
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if manager.Committed() || callbacks.stop != 0 {
		t.Fatal("an unreadable decision must never latch a resume")
	}
	if !manager.HistoryUnknown() {
		t.Fatal("an unreadable journal means unknown history")
	}
	if decision := manager.Decide(true, true, true); decision != DecisionReset {
		t.Fatalf("decision = %s, want Reset on fresh observations with unknown history", decision)
	}
	if reason := manager.ReportReason(); reason != "" {
		t.Fatalf("refusal reason = %q, want none: the unknown history still permits", reason)
	}
}

// The resumed decision re-creates the boot unit's gate before withholding
// food: a vanished flag must not turn the resumed reset into an unprotected
// boot. A re-create failure is reported but never refuses the resume -
// design §5.6 line 627 keeps a decision already made for this boot.
func TestRebootManagerResumeRecreatesGate(t *testing.T) {
	resumeJournal := func() *fakeRebootJournal {
		return &fakeRebootJournal{arming: &bootunit.ArmingState{
			Version: 1, Phase: bootunit.PhaseArmed, NodeUID: testRebootNodeUID,
			IncidentID: "incident-9", BeforeBootID: testRebootBootID, Source: bootunit.SourceAutonomous,
		}}
	}

	gates := 0
	manager, callbacks := newTestRebootManager(resumeJournal())
	manager.CreateFlag = func() error { gates++; return nil }
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if gates != 1 || !manager.Committed() || callbacks.stop != 1 {
		t.Fatalf("gates=%d committed=%t stop=%d, want one re-created gate and a latched resume",
			gates, manager.Committed(), callbacks.stop)
	}

	failing, failingCallbacks := newTestRebootManager(resumeJournal())
	failing.CreateFlag = func() error { return errors.New("state dir read-only") }
	if err := failing.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !failing.Committed() || failingCallbacks.stop != 1 {
		t.Fatal("a gate re-create failure must not refuse a decision already made for this boot")
	}
}

type countingArmingJournal struct {
	delegate *fakeRebootJournal
	onRead   func(*countingArmingJournal)
}

func (c *countingArmingJournal) ReadBudgetState(ctx context.Context) (*budget.State, error) {
	return c.delegate.ReadBudgetState(ctx)
}
func (c *countingArmingJournal) WriteBudgetState(
	ctx context.Context, mutate func(*budget.State) (*budget.State, error),
) error {
	return c.delegate.WriteBudgetState(ctx, mutate)
}
func (c *countingArmingJournal) ReadArmingState(ctx context.Context) (*bootunit.ArmingState, error) {
	if c.onRead != nil {
		c.onRead(c)
	}
	return c.delegate.ReadArmingState(ctx)
}
func (c *countingArmingJournal) WriteArmingState(ctx context.Context, arming *bootunit.ArmingState) error {
	return c.delegate.WriteArmingState(ctx, arming)
}

// stalledBudgetJournal blocks every budget write until the caller's context
// expires: it models a journal stuck on storage I/O, which must not hold
// the decision loop (and the watchdog feeding) unbounded.
type stalledBudgetJournal struct {
	fakeRebootJournal
}

func (j *stalledBudgetJournal) WriteBudgetState(
	ctx context.Context, _ func(*budget.State) (*budget.State, error),
) error {
	<-ctx.Done()
	return ctx.Err()
}

// A stalled budget persist is bounded: the commit still completes within the
// decision-loop budget, the in-memory charge stands, and the best-effort
// arming write cannot block either - the reset proceeds on the fresh
// evidence instead of feeding the watchdog indefinitely.
func TestRebootManagerCommitBoundedOnStalledJournal(t *testing.T) {
	journal := &stalledBudgetJournal{fakeRebootJournal{
		armingWriteErr: context.DeadlineExceeded,
	}}
	manager, callbacks := newTestRebootManager(journal)
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := manager.Commit(context.Background(), "test"); err != nil {
		t.Fatalf("a stalled journal must not refuse a permitted reset: %v", err)
	}
	if elapsed := time.Since(started); elapsed > commitTimeout+time.Second {
		t.Fatalf("commit took %s on a stalled journal, want it bounded near %s", elapsed, commitTimeout)
	}
	if !manager.Committed() || callbacks.stop != 1 || callbacks.reboot != 1 {
		t.Fatalf("committed=%t stop=%d reboot=%d; the reset must proceed",
			manager.Committed(), callbacks.stop, callbacks.reboot)
	}
}
