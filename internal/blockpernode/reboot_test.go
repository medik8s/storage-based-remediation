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
	testRebootBootID    = "boot-1"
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

func TestRebootManagerWriteFailureDoesNotCommit(t *testing.T) {
	journal := &fakeRebootJournal{armingWriteErr: errors.New("journal unavailable")}
	manager, callbacks := newTestRebootManager(journal)
	if err := manager.Load(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := manager.Commit(context.Background(), "test"); err == nil {
		t.Fatal("expected commit failure")
	}
	if manager.Committed() || callbacks.stop != 0 || callbacks.reboot != 0 || callbacks.committed != 0 {
		t.Fatalf("failed commit acted: committed=%v callbacks=%+v", manager.Committed(), callbacks)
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
			Version: 1, Phase: bootunit.PhaseArmed, NodeUID: testRebootNodeUID, BeforeBootID: "boot-0",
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
// report the incident ID and source (AGT-06).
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
// unprotected. The decision is retried on a later evaluation.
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
	// The arming write happened first and stays for diagnosis; it does not
	// make the reset protected.
	if journal.arming == nil || journal.arming.Phase != bootunit.PhaseArmed {
		t.Fatal("the recorded decision should remain for diagnosis")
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
