package blockpernode

import (
	"context"
	"fmt"
	"time"

	"github.com/go-logr/logr"

	"github.com/medik8s/storage-based-remediation/v5/internal/bootunit"
	"github.com/medik8s/storage-based-remediation/v5/internal/budget"
)

// armingReadAttempts bounds the Load-time retries of the arming-state read.
const armingReadAttempts = 3

// armingWriteTimeout bounds a Commit's arming-state write. Design §5.7 line
// 609: the agent waits at most two seconds for the journal operation and
// continues to reboot if the write fails.
const armingWriteTimeout = 2 * time.Second

// RebootJournal is the node-local state the reboot manager needs. The
// production implementation is *bootunit.Journal.
type RebootJournal interface {
	ReadBudgetState(context.Context) (*budget.State, error)
	WriteBudgetState(context.Context, func(*budget.State) (*budget.State, error)) error
	ReadArmingState(context.Context) (*bootunit.ArmingState, error)
	WriteArmingState(context.Context, *bootunit.ArmingState) error
}

// RebootDecision is the result of evaluating the local safety gates.
type RebootDecision string

const (
	DecisionFeed   RebootDecision = "Feed"
	DecisionReport RebootDecision = "Report"
	DecisionReset  RebootDecision = "Reset"
	DecisionNoop   RebootDecision = "Noop"
)

// RebootManager commits, charges and recovers the one autonomous reset
// allowed in a storage outage. It never disarms a watchdog: on commitment it
// stops feeding so an armed watchdog completes the reboot, and a software
// reboot is attempted as the fallback.
type RebootManager struct {
	Journal     RebootJournal
	NodeUID     string
	ConfigUID   string
	BootID      func() string
	Now         func() time.Time
	DetectOnly  bool
	Log         logr.Logger
	NewIncident func() (string, error)
	NewEpoch    func() (string, error)
	CreateFlag  func() error
	StopFeeding func()
	Reboot      func(reason string)
	OnCommitted func()
	// OnResumed runs when Load finds an armed decision recorded in the boot
	// that is still running: the reboot never happened, the decision is kept
	// and feeding stays withheld. It receives the recorded arming state so
	// the caller can report the incident ID and source.
	OnResumed func(*bootunit.ArmingState)

	ledger    *budget.Ledger
	committed bool
}

// Load reads the budget and any decision recorded in this boot. A decision
// recorded in the current boot is resumed: feeding stays stopped and the
// manager remains latched for the rest of the process lifetime.
func (m *RebootManager) Load(ctx context.Context) error {
	if m.Journal == nil {
		return fmt.Errorf("reboot manager has no journal")
	}
	if m.Now == nil {
		m.Now = time.Now
	}
	if m.NewIncident == nil {
		m.NewIncident = bootunit.NewIncidentID
	}
	if m.NewEpoch == nil {
		m.NewEpoch = budget.NewLocalEpochID
	}
	persist := func(state budget.State) error {
		// The persist is best-effort by design, so it is also BOUNDED: a
		// stalled storage write must never hold the decision loop up while
		// the watchdog keeps being fed. The in-memory charge stands either
		// way; the journal retries on its own schedule.
		persistCtx, cancel := context.WithTimeout(context.Background(), armingWriteTimeout)
		defer cancel()
		return m.Journal.WriteBudgetState(persistCtx, func(*budget.State) (*budget.State, error) {
			next := state
			return &next, nil
		})
	}
	recovered, err := m.Journal.ReadBudgetState(ctx)
	if err != nil {
		m.Log.Error(err, "Cannot read the reset-budget ledger; running with unknown history")
		recovered = nil
	}
	m.ledger = budget.NewLedger(recovered, persist)
	if m.ledger.DropForeignEpoch(m.NodeUID) {
		m.Log.Info("Discarded a reset-budget epoch charged by a different Node object", "nodeUID", m.NodeUID)
	}

	arming, err := m.Journal.ReadArmingState(ctx)
	for attempt := 1; err != nil && attempt < armingReadAttempts; attempt++ {
		// A transient read failure must not turn an armed current-boot
		// decision into "no decision": the resume below stops feeding, so
		// the read is retried before Load gives up and reports.
		m.Log.Info("Cannot read the reboot decision from the journal; retrying", "attempt", attempt, "error", err.Error())
		arming, err = m.Journal.ReadArmingState(ctx)
	}
	if err != nil {
		// Design §5.7 line 637: a replacement process that cannot read the
		// journal continues checking the conditions for an autonomous reboot
		// with fresh observations; it never invents a resume from unreadable
		// bytes, and a lost history permits a reboot again after the fresh
		// checks (design §5.6 line 585). The uncommitted manager plus the
		// unknown-history ledger IS that continuation.
		m.Log.Error(err,
			"Cannot read the reboot decision from the journal; the startup state is unresolved",
			"continuation", "fresh observations")
		return nil
	}
	if arming == nil || arming.Phase != bootunit.PhaseArmed {
		return nil
	}
	if m.NodeUID != "" && arming.NodeUID != "" && arming.NodeUID != m.NodeUID {
		m.Log.Info("Recorded reboot decision belongs to a different Node object; not resuming it",
			"decisionNodeUID", arming.NodeUID, "currentNodeUID", m.NodeUID)
		return nil
	}
	current := m.bootID()
	if current == "" || arming.BeforeBootID != current {
		// Recorded in an earlier boot: the boot unit handles the evidence.
		return nil
	}
	// The gate was created when the decision was made and a pod restart does
	// not clear it, but the decision must not depend on that: re-create it
	// best-effort so a vanished flag cannot turn the resumed reset into an
	// unprotected boot. Design §5.6 line 627 and §5.4 line 547 keep the
	// decision itself: an agent completes any reboot it already chose for
	// this boot, so a re-create failure is reported, never a resume refusal
	// that would strand a charged attempt on a node that keeps feeding.
	if m.CreateFlag != nil {
		if err := m.CreateFlag(); err != nil {
			m.Log.Error(err,
				"Cannot re-create the boot unit gate for the resumed reboot decision",
				"continuation", "the decision made for this boot", "incidentID", arming.IncidentID)
		}
	}
	m.commitLatch("resumed a reboot decision recorded in this boot", false)
	if m.OnResumed != nil {
		m.OnResumed(arming)
	}
	return nil
}

// Decide applies the reset decision table. API loss alone and storage loss
// alone never reset; the combined grace must have expired and the budget must
// permit one autonomous attempt.
func (m *RebootManager) Decide(storageUnhealthy, apiUnavailable, combinedOutage bool) RebootDecision {
	if m.committed {
		return DecisionNoop
	}
	if !storageUnhealthy || !apiUnavailable || !combinedOutage {
		return DecisionFeed
	}
	if m.DetectOnly {
		return DecisionReport
	}
	if m.ledger != nil && !m.ledger.PermitsAutonomous() {
		return DecisionReport
	}
	return DecisionReset
}

// ReportReason names why Decide refused a reset: the budget denied the
// attempt, or the configuration disabled it. The empty string means Decide
// did not report a refusal.
func (m *RebootManager) ReportReason() string {
	if !m.committed && m.DetectOnly {
		return budget.ReasonReportDetectOnly
	}
	if m.ledger != nil && !m.ledger.PermitsAutonomous() {
		return m.ledger.Exhausted()
	}
	return ""
}

func (m *RebootManager) HistoryUnknown() bool {
	return m.ledger == nil || m.ledger.HistoryUnknown()
}

// Commit opens the boot unit's gate, charges the autonomous attempt, records
// the decision and then stops feeding and asks for the reset.
//
// The order is load-bearing. The gate comes first: without it the pre-kubelet
// unit skips the next boot and the reset would return the Node unprotected,
// so a gate failure refuses the reset BEFORE the budget is charged - the
// refusal stays retryable through the decision loop and the outage keeps its
// one unused attempt. The arming write comes last and is best-effort by
// design (§5.6 decision table: "Try to write the autonomous reboot decision
// to the host journal. Reboot even if the write fails"; §5.7 line 609 bounds
// the journal operation at two seconds) - a failed write never blocks a
// permitted reboot, it only degrades the next boot's evidence, which the
// design tolerates (§5.1 row 16: a lost record can allow one more reboot).
// commitTimeout bounds the whole decision-loop wait: the budget persist and
// the arming write are each bounded at armingWriteTimeout, and the total
// sum must stay small enough that one stalled journal still leaves the
// process (and the host lock) responsive.
const commitTimeout = 5 * time.Second

func (m *RebootManager) Commit(ctx context.Context, reason string) error {
	if m.committed {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, commitTimeout)
	defer cancel()
	// One read, one decision: the same verified ID must reach the budget
	// attempt and the arming record, never a mix of a successful and a
	// later-failing read.
	bootID := m.bootID()
	if bootID == "" {
		// Design 5.7: a missing or invalid boot ID postpones any new
		// requested or autonomous reboot. Committing with an invented ID
		// would poison the resume comparison at the next start.
		return fmt.Errorf("refusing the reset: the host boot ID is not readable")
	}
	incidentID, err := m.NewIncident()
	if err != nil {
		return fmt.Errorf("create incident ID: %w", err)
	}
	epochID, err := m.NewEpoch()
	if err != nil || epochID == "" {
		epochID = "local-" + incidentID
	}
	if m.CreateFlag != nil {
		if err := m.CreateFlag(); err != nil {
			return fmt.Errorf("open the boot unit gate for the protected reset (incident %s): %w", incidentID, err)
		}
	}
	if m.ledger != nil {
		attempt := budget.Attempt{
			ID: incidentID, EpochID: epochID, Kind: budget.KindAutonomous,
			NodeUID: m.NodeUID, ConfigUID: m.ConfigUID, BootID: bootID,
			TS: m.Now(),
		}
		if err := m.ledger.Charge(attempt, m.Now()); err != nil {
			// The ledger is the authority for the in-memory charge; the
			// journal write retries on its own schedule.
			m.Log.Error(err, "Cannot persist the reset-budget charge; the in-memory budget is charged",
				"incidentID", incidentID, "epochID", epochID)
		}
	}
	arming := &bootunit.ArmingState{
		Version: 1, Phase: bootunit.PhaseArmed, NodeUID: m.NodeUID, ConfigUID: m.ConfigUID,
		IncidentID: incidentID, BeforeBootID: bootID, Source: bootunit.SourceAutonomous,
	}
	writeCtx, cancel := context.WithTimeout(ctx, armingWriteTimeout)
	defer cancel()
	if err := m.Journal.WriteArmingState(writeCtx, arming); err != nil {
		m.Log.Error(err, "Cannot record the reboot decision in the journal; continuing the committed reset per design 5.6",
			"incidentID", incidentID)
	}
	m.commitLatch(reason, true)
	return nil
}

func (m *RebootManager) commitLatch(reason string, triggerReboot bool) {
	m.committed = true
	if m.StopFeeding != nil {
		m.StopFeeding()
	}
	if m.OnCommitted != nil {
		m.OnCommitted()
	}
	if triggerReboot && m.Reboot != nil {
		m.Reboot(reason)
	}
}

func (m *RebootManager) Committed() bool { return m.committed }

// ObserveHealthySince lets the recovery clock clear the outage epoch after
// storage stays healthy for the configured recovery period.
func (m *RebootManager) ObserveHealthySince(since, now time.Time, recovery time.Duration) {
	if m.ledger != nil {
		m.ledger.ObserveHealthySince(since, now, recovery)
	}
}

func (m *RebootManager) bootID() string {
	if m.BootID == nil {
		return ""
	}
	return m.BootID()
}
