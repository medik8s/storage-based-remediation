package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/agent"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/bootunit"
	"github.com/medik8s/storage-based-remediation/v5/internal/budget"
	"github.com/medik8s/storage-based-remediation/v5/internal/controller"
	"github.com/medik8s/storage-based-remediation/v5/internal/hostlock"
	"github.com/medik8s/storage-based-remediation/v5/internal/mocks"
	"github.com/medik8s/storage-based-remediation/v5/internal/noderestrictions"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
	"github.com/medik8s/storage-based-remediation/v5/internal/watchdog"
)

// Bounds for one Node restriction write. The Writer reads the Node, checks
// eligibility, and writes conditionally; a conflict costs another read, so the
// attempts stay few and each API call keeps its own deadline.
const (
	nodeWriteAttempts    = 3
	nodeWriteRetryDelay  = time.Second
	nodeWriteCallTimeout = 2 * time.Second
)

// blockPerNodeScheme registers the types the BlockPerNode peer manager and
// the observation writer use. It is separate from the shared-storage scheme so
// the agent does not need the full operator scheme in this mode.
func blockPerNodeScheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add SBR types to scheme: %w", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add core types to scheme: %w", err)
	}
	if err := appsv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add apps types to scheme: %w", err)
	}
	if err := storagev1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add storage types to scheme: %w", err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		return nil, fmt.Errorf("add coordination types to scheme: %w", err)
	}
	return scheme, nil
}

// newBlockPerNodeClient returns a direct, uncached client for the observation
// writer. It must not depend on the peer manager cache: the writer has to keep
// working while the peer manager is starting or recovering.
func newBlockPerNodeClient(restConfig *rest.Config) (client.Client, error) {
	scheme, err := blockPerNodeScheme()
	if err != nil {
		return nil, err
	}
	return client.NewWithWatch(restConfig, client.Options{Scheme: scheme})
}

// startBlockPerNodePeerManager starts the API-side peer controller before the
// local probe is opened. Its lifetime is tied to ctx, not to probe I/O. This
// is the AGT-03 separation point; the full peer claim/cleanup policy remains
// SAF-02/06/07/08/09 work.
func startBlockPerNodePeerManager(
	ctx context.Context,
	restConfig *rest.Config,
	nodeID uint16,
	nodeName, configName, namespace string,
	log logr.Logger,
) error {
	if restConfig == nil {
		var err error
		restConfig, err = ctrl.GetConfig()
		if err != nil {
			return fmt.Errorf("get Kubernetes config: %w", err)
		}
	}
	scheme, err := blockPerNodeScheme()
	if err != nil {
		return err
	}
	ctrl.SetLogger(log)
	mgr, err := ctrl.NewManager(restConfig, ctrl.Options{Scheme: scheme})
	if err != nil {
		return fmt.Errorf("create peer manager: %w", err)
	}
	reconciler := &controller.SBRRemediationReconciler{
		Client: mgr.GetClient(),
		Scheme: mgr.GetScheme(),
		// The deprecated recorder API matches the rest of the codebase; the
		// replacement returns client-go's internal experimental interface.
		Recorder: mgr.GetEventRecorderFor("sbr-agent-blockpernode-peer"), //nolint:staticcheck // SA1019
	}

	// The shared SBD devices do not exist in BlockPerNode. The reconciler
	// guards fencing on nil devices; probe publication is handled separately.
	reconciler.SetSBRDevices(nil, nil)
	reconciler.SetOwnNodeInfo(nodeID, nodeName)
	reconciler.SetSBRConfigRef(configName, namespace)

	// BlockPerNode reads live objects before every write, so it gets the uncached
	// API reader. Node restrictions change only through the Writer, which needs the
	// typed client-go Node client.
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes clientset: %w", err)
	}
	reconciler.SetBlockPerNode(mgr.GetAPIReader(), noderestrictions.Writer{
		Nodes: clientset.CoreV1().Nodes(),
		Retry: noderestrictions.Retry{
			Attempts:    nodeWriteAttempts,
			Delay:       nodeWriteRetryDelay,
			CallTimeout: nodeWriteCallTimeout,
		},
	})

	if err := reconciler.SetupWithManager(mgr, namespace); err != nil {
		return fmt.Errorf("setup peer controller: %w", err)
	}
	go func() {
		if err := mgr.Start(ctx); err != nil && ctx.Err() == nil {
			log.Error(err, "BlockPerNode peer manager stopped")
		}
	}()
	return nil
}

// runBlockPerNodeMode starts the peer manager first, then the private probe.
// A probe open or I/O failure is reported but never cancels the peer manager;
// the probe is retried while the process remains alive.
func runBlockPerNodeMode(
	ctx context.Context,
	restConfig *rest.Config,
	devicePath, watchdogPath, nodeName, configName, namespace string,
	nodeID uint16,
	interval, timeout time.Duration,
	maxFailures int,
	detectOnly bool,
	rebootMethod string,
	log logr.Logger,
) error {
	if configName == "" {
		configName = strings.TrimSpace(os.Getenv("SBR_CONFIG_NAME"))
	}
	if restConfig == nil {
		var err error
		restConfig, err = ctrl.GetConfig()
		if err != nil {
			return fmt.Errorf("get Kubernetes config: %w", err)
		}
	}
	if err := startBlockPerNodePeerManager(ctx, restConfig, nodeID, nodeName, configName, namespace, log); err != nil {
		return err
	}
	observationClient, err := newBlockPerNodeClient(restConfig)
	if err != nil {
		log.Error(err, "Cannot create BlockPerNode observation client; the storage condition will not be published")
	}
	reportLifecycleEvent := agentLifecycleEventReporter(observationClient, nodeName, namespace, log)
	// One process owns the host watchdog and journal. The peer controller
	// above keeps running when this process loses the host lock.
	lock, err := acquireBlockPerNodeHostLock(ctx, hostlock.Acquire, reportLifecycleEvent, log)
	if err != nil {
		return err
	}
	if lock == nil {
		return nil
	}
	defer func() {
		if err := lock.Release(); err != nil {
			log.Error(err, "Release BlockPerNode host lock")
		}
	}()
	// Set when a reboot decision is committed or resumed in this boot
	// (before the watchdog start, so the exit path below can see it): an
	// armed watchdog is the committed reset's fallback, and disarming it
	// after the decision - while a stalled software reboot waits - would
	// cancel the reset the decision charged for.
	var rebootCommitted atomic.Bool
	// The journal is opened only after the host lock is held: the lock must
	// precede the first mutable journal load.
	journal := openNodeJournal(log)
	if journal == nil {
		log.Info("BlockPerNode journal is unavailable; reboot history is Unknown until a later AGT-06/09 slice wires it")
	}
	wd, wdCancel, wdDone := startBlockPerNodeWatchdog(
		ctx, watchdogPath, detectOnly, *watchdogTestOnly, reportLifecycleEvent, log)
	if wd != nil {
		defer func() {
			// A committed or resumed reboot decision has already stopped
			// feeding, and the armed watchdog is that reset's fallback:
			// disarming - or closing, which on a non-nowayout device is a
			// magic-close disarm - would remove the reset entirely while a
			// stalled software reboot still waits. Keep the handle open and
			// let the hardware timeout or the reboot command finish the
			// reset.
			if rebootCommitted.Load() {
				log.Info("Reboot decision committed for this boot; the watchdog stays armed as the reset fallback")
				return
			}
			// A planned stop must disarm the watchdog through the verified
			// path: a bare close never counts as disarm. The feeder has
			// already stopped; the cancel defer below runs first.
			if real, ok := wd.(*watchdog.Watchdog); ok {
				if err := real.DisarmVerified(); err != nil {
					log.Error(err, "Disarm BlockPerNode watchdog; the device may still be armed",
						"reason", "WatchdogDisarmFailed")
					reportLifecycleEvent.warning("WatchdogDisarmFailed", err.Error())
				}
			}
			if err := wd.Close(); err != nil {
				log.Error(err, "Close BlockPerNode watchdog")
			}
		}()
	}
	if wdCancel != nil {
		defer func() {
			wdCancel()
			<-wdDone
		}()
	}

	serveBlockPerNodeMetrics(log)
	configEvent := bpnConfigEventReporter(observationClient, configName, namespace, log)
	rebootManager, committed := startBlockPerNodeRebootManager(
		ctx, journal, observationClient, nodeName, configName, namespace,
		detectOnly, rebootMethod, wdCancel, &rebootCommitted, configEvent, log)
	// The boot unit gate for the NEXT boot opens after a durable journal
	// write (RecordRunning), under the same host lock and journal this path
	// already owns.
	bootUnitNodeUID := setupBlockPerNodeBootUnit(ctx, observationClient, nodeName, journal, detectOnly, log)

	// The combined-outage provider: the live API reachability classifier. The baseline for the Node identity check is
	// the boot unit's enrollment binding; without it (unit disabled or its
	// setup failed) a bounded startup lookup supplies one, and when that
	// also fails the identity check compares nothing rather than trust an
	// identity it cannot show.
	apiProbe, probeErr := blockpernode.NewHTTPProbe(restConfig, namespace)
	if probeErr != nil {
		log.Error(probeErr, "Cannot build the live API reachability probe; the decision table never selects a reset")
	}
	apiOutage := startBlockPerNodeAPIOutageTracker(ctx, observationClient, apiProbe, nodeName,
		bootUnitNodeUID, *totalOutageGracePeriodFlag, configEvent, log)

	producer := sbdprotocol.Producer{
		BootID:      readBootID(),
		Incarnation: uuid.New(),
	}

	openReporter := &probeOpenReporter{
		publish: reportLifecycleEvent, nodeName: nodeName, devicePath: devicePath,
	}
	retry := time.NewTicker(interval)
	defer retry.Stop()
	for {
		device, reason, err := blockpernode.OpenProbe(devicePath, true)
		if err != nil {
			openReporter.report(reason, err)
			log.Error(err, "BlockPerNode probe is unavailable; peer manager continues",
				"devicePath", devicePath, "reason", reason)
			select {
			case <-ctx.Done():
				return nil
			case <-retry.C:
				continue
			}
		}
		// A successful open ends a reported open-failure streak: emit the
		// matching recovery event so no Warning is left without closure.
		openReporter.recovered()
		probe, err := blockpernode.NewProbe(device, interval, timeout, maxFailures, producer)
		if err != nil {
			_ = device.Close()
			return fmt.Errorf("create BlockPerNode probe: %w", err)
		}
		log.Info("Starting BlockPerNode private probe", "devicePath", devicePath,
			"interval", interval, "timeout", timeout, "maxFailures", maxFailures)
		probeDone := make(chan struct{})
		go func() {
			defer close(probeDone)
			probe.Run(ctx)
		}()
		go func() {
			sentinel := time.NewTicker(interval)
			defer sentinel.Stop()
			for {
				if status := probe.Status(); status.Healthy {
					if err := createPreflightSentinel(); err == nil {
						return
					} else {
						log.Error(err, "Create BlockPerNode readiness sentinel; retrying")
					}
				}
				select {
				case <-ctx.Done():
					return
				case <-sentinel.C:
				}
			}
		}()
		if observationClient != nil {
			go runAgentObservationLoop(ctx, observationClient, nodeName,
				producer, interval, timeout, maxFailures, probe.Status, committed, reportLifecycleEvent, log)
		}
		// The rejoin release and the reset decision start with the probe:
		// without one there is no storage evidence and no reset and no
		// rejoin to evaluate. The recovery window comes from the probe's
		// own streak tracking, so a failure and recovery lying between two
		// evaluations cannot keep a stale health window.
		go runBlockPerNodeRebootLoop(ctx, rebootManager, apiOutage,
			probe.Status, maxFailures, interval, timeout, *autonomousRebootRecoveryPeriodFlag,
			configEvent, log)
		// The rejoin release retries the enrollment when the startup binding
		// is missing (for example the API was unreachable at agent start):
		// a postponed release must not stay postponed forever.
		enroll := func() string {
			return setupBlockPerNodeBootUnit(ctx, observationClient, nodeName, journal, detectOnly, log)
		}
		startBlockPerNodeRejoin(ctx, observationClient, nodeName, journal,
			bootUnitNodeUID, enroll, probe.Status, log)
		<-ctx.Done()
		<-probeDone
		// Do not close the device here. A kernel read/write may still be
		// blocked after Run returns; closing underneath it is unsafe. The
		// process exits after this function, which closes the descriptor.
		status := probe.Status()
		log.Info("BlockPerNode probe stopped", "healthy", status.Healthy,
			"failures", status.Failures, "reason", status.Reason)
		return nil
	}
}

// agentEventReporter reports local-agent degradation (for example
// LocalAgentConflict or WatchdogDeviceInvalid) and probe state transitions so
// it is visible through events, not only through agent logs (design §5.11).
// A nil reporter is a valid no-op.
type agentEventReporter func(eventType, reason, message string)

func (r agentEventReporter) warning(reason, message string) {
	if r != nil {
		r(corev1.EventTypeWarning, reason, message)
	}
}

func (r agentEventReporter) normal(reason, message string) {
	if r != nil {
		r(corev1.EventTypeNormal, reason, message)
	}
}

// lifecycleEventQueueSize bounds the pending agent lifecycle events. Events
// are transition-only, so a small queue is generous; a full queue drops
// events rather than blocking the caller.
const lifecycleEventQueueSize = 16

// agentLifecycleEventReporter returns a best-effort reporter that publishes a
// Warning or Normal Event on the agent's own Node. Publishing is best effort:
// a lost event never blocks the agent.
//
// Events are delivered by a single background worker so a slow Event request
// cannot consume the caller's deadline: the reporter is also used from inside
// the observation writer's publication path, whose deadline bounds the Node
// condition patch.
//
// The Event is created directly instead of through a record.EventRecorder:
// the client-go recorder derives the Event namespace from the involved
// object, and a Node reference produces an empty-namespace Event that the
// API server silently drops. Both namespaces must be set explicitly.
func agentLifecycleEventReporter(
	c client.Client,
	nodeName, namespace string,
	log logr.Logger,
) agentEventReporter {
	if c == nil || nodeName == "" || namespace == "" {
		return func(eventType, reason, message string) {}
	}
	queue := make(chan corev1.Event, lifecycleEventQueueSize)
	go func() {
		for event := range queue {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			if err := c.Create(ctx, &event); err != nil {
				log.Error(err, "Cannot publish agent lifecycle event", "reason", event.Reason)
			}
			cancel()
		}
	}()
	return func(eventType, reason, message string) {
		event := corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: strings.ToLower(reason) + "-",
				Namespace:    namespace,
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:       "Node",
				Name:       nodeName,
				APIVersion: "v1",
				// The API server rejects an Event whose involvedObject
				// namespace does not match the Event namespace, even for a
				// cluster-scoped Node reference.
				Namespace: namespace,
			},
			Reason:         reason,
			Message:        message,
			Type:           eventType,
			Source:         corev1.EventSource{Component: "sbr-agent", Host: nodeName},
			FirstTimestamp: metav1.Now(),
			LastTimestamp:  metav1.Now(),
			Count:          1,
		}
		select {
		case queue <- event:
		default:
			log.Info("Agent lifecycle event dropped: the queue is full", "reason", reason)
		}
	}
}

// acquireBlockPerNodeHostLock returns nil, nil when another process owns the
// lock or the filesystem cannot lock it. The caller then keeps the peer
// controller alive until shutdown without local watchdog or journal writes.
func acquireBlockPerNodeHostLock(
	ctx context.Context,
	acquire func() (*hostlock.Lock, error),
	report agentEventReporter,
	log logr.Logger,
) (*hostlock.Lock, error) {
	lock, err := acquire()
	if err != nil {
		if errors.Is(err, hostlock.ErrConflict) || errors.Is(err, hostlock.ErrUnsupported) {
			log.Error(err, "BlockPerNode host lock is unavailable; peer controller continues without local watchdog or journal",
				"reason", "LocalAgentConflict")
			report.warning("LocalAgentConflict", err.Error())
			<-ctx.Done()
			return nil, nil
		}
		return nil, fmt.Errorf("acquire BlockPerNode host lock: %w", err)
	}
	return lock, nil
}

// startBlockPerNodeWatchdog qualifies and starts the watchdog feeder. An
// invalid or unusable device returns no watchdog: the agent continues local
// probing and condition publication without watchdog coverage.
func startBlockPerNodeWatchdog(
	ctx context.Context,
	path string,
	detectOnly, testOnly bool,
	report agentEventReporter,
	log logr.Logger,
) (mocks.WatchdogInterface, context.CancelFunc, chan struct{}) {
	var wd mocks.WatchdogInterface
	var petInterval time.Duration
	switch {
	case detectOnly || testOnly:
		wd = mocks.NewMockWatchdog(path)
		wdTimeout, err := wd.Timeout()
		if err != nil {
			log.Error(err, "Read BlockPerNode watchdog timeout; continuing without watchdog coverage")
			_ = wd.Close()
			return nil, nil, nil
		}
		petInterval, err = blockPerNodePetInterval(wdTimeout)
		if err != nil {
			log.Error(err, "BlockPerNode watchdog timeout is not usable; continuing without watchdog coverage")
			_ = wd.Close()
			return nil, nil, nil
		}
	default:
		qualification, err := watchdog.QualifyWithLogger(path, log)
		if err != nil {
			log.Error(err, "BlockPerNode watchdog is not qualified; continuing without watchdog coverage",
				"reason", "WatchdogDeviceInvalid")
			report.warning("WatchdogDeviceInvalid", err.Error())
			return nil, nil, nil
		}
		petInterval, err = blockPerNodePetInterval(qualification.Timeout)
		if err != nil {
			qualification.DiscardWithLogger(log)
			log.Error(err, "BlockPerNode watchdog timeout is not usable; continuing without watchdog coverage")
			return nil, nil, nil
		}
		real, err := watchdog.NewFromQualification(qualification, log)
		if err != nil {
			qualification.DiscardWithLogger(log)
			log.Error(err, "Take ownership of the qualified BlockPerNode watchdog; continuing without watchdog coverage",
				"reason", "WatchdogDeviceInvalid", "identity", qualification.Identity)
			return nil, nil, nil
		}
		wd = real
	}
	wdCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(petInterval)
		defer ticker.Stop()
		for {
			select {
			case <-wdCtx.Done():
				return
			case <-ticker.C:
				if err := wd.Pet(); err != nil {
					log.Error(err, "Pet BlockPerNode watchdog")
				}
			}
		}
	}()
	return wd, cancel, done
}

// bpnIdentityLookupTimeout bounds the startup Node and configuration reads
// that bind the journal identity. They run before the probe starts, so a
// stalled API GET must not delay probe startup.
const bpnIdentityLookupTimeout = 10 * time.Second

// blockPerNodeAPIOutage reports the API-loss inputs of the reset decision
// table: whether the API is unreachable and whether the combined
// storage-plus-API outage window has passed its grace period. The provider
// is the API reachability classifier: a bounded, authenticated, live request
// evaluated against the classification table of design §5.5. A nil provider
// means no classification is available, and the decision table never selects
// a reset without API-loss inputs: API loss alone never resets, and storage
// loss alone never resets.
//
// Every evaluation passes the loop's CURRENT storage verdict. The classifier
// owns the API-call contract: a healthy storage verdict performs no
// reachability request at all - the storage failure is what starts the
// API-loss evaluation, so healthy nodes consume no API calls.
type blockPerNodeAPIOutage func(storageUnhealthy bool) (apiUnavailable, combinedOutage bool)

// startBlockPerNodeRebootManager loads the journal budget and any reboot
// decision recorded for this boot. A decision recorded in the boot that is
// still running is resumed: feeding stays withheld so the armed watchdog
// completes the reboot, and the incident is reported (event on the SBR
// configuration object plus the resumed-decisions counter).
func startBlockPerNodeRebootManager(
	ctx context.Context,
	journal *bootunit.Journal,
	c client.Client,
	nodeName, configName, namespace string,
	detectOnly bool,
	rebootMethod string,
	wdCancel context.CancelFunc,
	rebootCommitted *atomic.Bool,
	configEvent func(eventType, reason, message string),
	log logr.Logger,
) (*blockpernode.RebootManager, func() bool) {
	if rebootCommitted == nil {
		rebootCommitted = &atomic.Bool{}
	}
	committed := rebootCommitted
	if journal == nil {
		return nil, committed.Load
	}
	nodeUID, configUID := blockPerNodeIdentity(ctx, c, nodeName, configName, namespace, log)
	manager := &blockpernode.RebootManager{
		Journal: journal, NodeUID: nodeUID, ConfigUID: configUID,
		BootID:      currentHostBootID,
		Log:         log,
		DetectOnly:  detectOnly || rebootMethod == RebootMethodNone,
		NewIncident: bootunit.NewIncidentID,
		NewEpoch:    budget.NewLocalEpochID,
		StopFeeding: func() {
			if wdCancel != nil {
				wdCancel()
			}
		},
		OnCommitted: func() { committed.Store(true) },
		OnResumed: func(arming *bootunit.ArmingState) {
			rebootDecisionsResumedCounter.Inc()
			if configEvent != nil {
				configEvent(corev1.EventTypeWarning, EventReasonRebootDecisionResumed,
					fmt.Sprintf("Resumed a reboot decision recorded in this boot"+
						" (incident %s, source %s); watchdog petting is withheld",
						arming.IncidentID, arming.Source))
			}
		},
		Reboot: func(reason string) { rebootBlockPerNode(rebootMethod, reason, log) },
	}
	if err := manager.Load(ctx); err != nil {
		log.Error(err, "Cannot load the BlockPerNode reboot journal")
	}
	// The arming gate belongs to the boot unit: with the unit disabled
	// there is no next-boot protection to demand, and a failed flag write
	// must never veto a reset the decision table permitted. With the unit
	// enabled, Commit refuses a reset whose protection it cannot arm.
	if *bootUnitEnabled {
		manager.CreateFlag = bootunit.CreateArmingFlag
	}
	if manager.Committed() {
		committed.Store(true)
	}
	return manager, committed.Load
}

// blockPerNodeIdentity binds the journal budget and the reboot decision to
// the Node and configuration that own this agent. Empty values stay unbound
// in the budget, never bound to another identity. The lookups carry their
// own deadline: this runs before the probe starts, and a stalled API GET
// must not delay probe startup. An expired lookup leaves the identity
// unbound, never partially verified.
// startBlockPerNodeAPIOutageTracker builds the reachability classifier
// provider: the live API evaluation and combined-outage grace. The provider
// receives the loop's current storage verdict on every evaluation and
// performs the live request pair only while that verdict is unhealthy - no
// informer path, no background ticker, no request on a healthy node.
func startBlockPerNodeAPIOutageTracker(
	ctx context.Context,
	c client.Client,
	probe blockpernode.APIProbe,
	nodeName, enrolledNodeUID string,
	gracePeriod time.Duration,
	configEvent func(eventType, reason, message string),
	log logr.Logger,
) blockPerNodeAPIOutage {
	if c == nil || probe == nil {
		return nil
	}
	baseline := enrolledNodeUID
	if baseline == "" {
		baseline, _ = blockPerNodeIdentity(ctx, c, nodeName, "", "", log)
	}
	tracker := &blockpernode.APIOutageTracker{
		Check: func(ctx context.Context) blockpernode.APICheckResult {
			return blockpernode.LiveAPICheck(ctx, probe, c, nodeName, baseline, log)
		},
		GracePeriod: gracePeriod,
		Report:      apiOutageReporter(configEvent, log),
		Log:         log,
	}
	return func(storageUnhealthy bool) (bool, bool) {
		return tracker.Outage(ctx, storageUnhealthy)
	}
}

// apiOutageReporter reports classification changes on the configuration
// object (and the log): one event per state change, never one per
// evaluation, so a sustained outage costs a single notification. The
// reached-and-healthy state reports the recovery of a previously reported
// classification.
func apiOutageReporter(
	configEvent func(eventType, reason, message string),
	log logr.Logger,
) func(blockpernode.APICheckResult) {
	return func(res blockpernode.APICheckResult) {
		switch {
		case res.Reachability == blockpernode.APIUnreachable:
			log.Error(nil, "Storage is unhealthy and the live API check cannot reach the API server",
				"detail", res.Detail)
			if configEvent != nil {
				configEvent(corev1.EventTypeWarning, EventReasonAPIOutageUnreachable,
					"The live API check cannot reach the API server while storage is unhealthy: "+res.Detail)
			}
		case res.Reachability == blockpernode.APIDegraded:
			log.Error(nil, "The live API check degraded; a degradation is never combined-outage evidence",
				"detail", res.Detail)
			if configEvent != nil {
				configEvent(corev1.EventTypeWarning, EventReasonAPIOutageDegraded,
					"The live API check degraded (not an outage): "+res.Detail)
			}
		case res.IdentityMismatch:
			log.Error(nil, "The own Node object is absent or was replaced", "detail", res.Detail)
			if configEvent != nil {
				configEvent(corev1.EventTypeWarning, EventReasonAPIIdentityMismatch,
					"Node identity mismatch: "+res.Detail)
			}
		default:
			log.Info("The live API check recovered; the combined-outage window is reset")
			if configEvent != nil {
				configEvent(corev1.EventTypeNormal, EventReasonAPIOutageRecovered,
					"The live API check recovered; the combined-outage window is reset")
			}
		}
	}
}

func blockPerNodeIdentity(
	ctx context.Context,
	c client.Client,
	nodeName, configName, namespace string,
	log logr.Logger,
) (nodeUID, configUID string) {
	if c == nil {
		return "", ""
	}
	lookupCtx, cancel := context.WithTimeout(ctx, bpnIdentityLookupTimeout)
	defer cancel()
	node := &corev1.Node{}
	if err := c.Get(lookupCtx, client.ObjectKey{Name: nodeName}, node); err != nil {
		if lookupCtx.Err() == nil {
			log.V(1).Info("Cannot read own Node UID; the reset budget will be unbound", "error", err.Error())
		} else {
			log.V(1).Info("Reading own Node UID timed out; the reset budget will be unbound")
		}
	} else {
		nodeUID = string(node.UID)
	}
	if configName == "" || namespace == "" {
		return nodeUID, ""
	}
	config := &v1alpha1.StorageBasedRemediationConfig{}
	if err := c.Get(lookupCtx, client.ObjectKey{Namespace: namespace, Name: configName}, config); err != nil {
		if lookupCtx.Err() == nil {
			log.V(1).Info("Cannot read the SBR configuration UID; the reset budget will be unbound", "error", err.Error())
		} else {
			log.V(1).Info("Reading the SBR configuration UID timed out; the reset budget will be unbound")
		}
		return nodeUID, ""
	}
	return nodeUID, string(config.UID)
}

// runBlockPerNodeRebootLoop evaluates the reset decision table on every probe
// interval. It never starts feeding again after a commitment: a committed
// manager reports Noop and the loop stays quiet for the rest of the boot.
func runBlockPerNodeRebootLoop(
	ctx context.Context,
	manager *blockpernode.RebootManager,
	apiOutage blockPerNodeAPIOutage,
	status func() blockpernode.ProbeStatus,
	maxFailures int,
	interval, probeTimeout time.Duration,
	recoveryPeriod time.Duration,
	configEvent func(eventType, reason, message string),
	log logr.Logger,
) {
	if manager == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	reportedRefusal := false
	for {
		probeStatus := status()
		storageUnhealthy := probeStatus.Failures >= maxFailures
		// The budget epoch clears only from the probe's own streak: a
		// recovery interrupts the window at the transition, never between
		// two evaluations. The observation standard applies here as well,
		// not only inside the probe: the window advances on a claimed
		// healthy run only while results stay fresh at the decision point
		// (SAF-04: failed or expired probes and gaps in fresh observations
		// restart the timer), so a status whose healthy run predates an
		// unobserved gap cannot credit time nobody observed. One clock
		// sample covers the freshness bound and the elapsed time, so a
		// pause that begins after the sample stays outside the measured
		// interval.
		loopNow := time.Now()
		if manager != nil && probeStatus.Healthy && !probeStatus.HealthySince.IsZero() &&
			loopNow.Sub(probeStatus.LastAttemptAt) <= probeTimeout+interval {
			manager.ObserveHealthySince(probeStatus.HealthySince, loopNow, recoveryPeriod)
		}
		var apiUnavailable, combinedOutage bool
		if apiOutage != nil {
			// The classifier owns the API-call contract: every evaluation
			// reports the loop's CURRENT storage verdict, and a healthy
			// verdict performs no reachability request at all - the storage
			// failure is what starts the API-loss evaluation, so healthy
			// nodes consume no API calls.
			apiUnavailable, combinedOutage = apiOutage(storageUnhealthy)
			// The live check can run up to its request deadline, and storage
			// can recover while it is in flight. A commitment never rides a
			// stale sample: recheck storage after the evaluation.
			if storageUnhealthy {
				storageUnhealthy = status().Failures >= maxFailures
			}
		}
		switch manager.Decide(storageUnhealthy, apiUnavailable, combinedOutage) {
		case blockpernode.DecisionReset:
			if err := manager.Commit(ctx, "combined storage and API outage"); err != nil {
				log.Error(err, "Cannot commit the BlockPerNode autonomous reset")
			}
		case blockpernode.DecisionReport:
			// The refusal is reported once per outage (design 5.6): the
			// watchdog keeps feeding while the reason is visible. A budget
			// refusal is BudgetExhausted; a reset disabled by configuration
			// (detect-only, or a none reboot method) reports ResetDisabled -
			// the budget never denied that attempt (design 5.6).
			if reason := manager.ReportReason(); reason != "" && !reportedRefusal {
				reportedRefusal = true
				message := reason
				if manager.HistoryUnknown() {
					message = reason + " (history unknown: the journal could not be read)"
				}
				log.Info("BlockPerNode autonomous reset is not permitted; feeding continues", "refusal", message)
				if configEvent != nil {
					if reason == budget.ReasonReportDetectOnly {
						configEvent(corev1.EventTypeWarning, reason,
							"BlockPerNode keeps feeding: the reset is disabled by configuration")
					} else {
						configEvent(corev1.EventTypeWarning, EventReasonBudgetExhausted,
							"BlockPerNode keeps feeding: "+message)
					}
				}
			}
			log.V(1).Info("BlockPerNode autonomous reset is not permitted",
				"reason", manager.ReportReason(),
				"storageUnhealthy", storageUnhealthy, "apiUnavailable", apiUnavailable)
		case blockpernode.DecisionFeed:
			reportedRefusal = false
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// rebootBlockPerNode executes the configured reset after the decision is
// durable. The command list mirrors the shared-mode executeSelfFencing
// fallbacks; nothing here may run before Commit persisted the decision.
func rebootBlockPerNode(method, reason string, log logr.Logger) {
	switch method {
	case RebootMethodNone:
		log.Error(nil, "BlockPerNode reset disabled by reboot method none", "reason", reason)
		return
	case RebootMethodSystemctlReboot:
		commands := []string{
			"systemctl reboot --force --force",
			"nsenter -m/proc/1/ns/mnt -- systemctl reboot --force --force",
			"reboot -f",
			"nsenter -m/proc/1/ns/mnt -- reboot -f",
			"sh -c 'echo b > /proc/sysrq-trigger'",
		}
		for i, command := range commands {
			log.Error(nil, "Attempting BlockPerNode reboot", "method", i+1, "command", command)
			parts := strings.Fields(command)
			if strings.HasPrefix(command, "sh -c ") {
				parts = []string{"sh", "-c", "echo b > /proc/sysrq-trigger"}
			}
			if err := exec.Command(parts[0], parts[1:]...).Run(); err == nil {
				return
			}
		}
		panic(fmt.Sprintf("BlockPerNode self-fencing reboot failed: %s", reason))
	default:
		panic(fmt.Sprintf("BlockPerNode self-fencing: %s", reason))
	}
}

// setupBlockPerNodeBootUnit installs and gates the pre-kubelet unit in
// BlockPerNode mode. It runs after the host lock and journal are
// established; the returned Node UID (empty when disabled or failed) gates
// the rejoin release.
func setupBlockPerNodeBootUnit(
	ctx context.Context,
	c client.Client,
	nodeName string,
	journal *bootunit.Journal,
	detectOnly bool,
	log logr.Logger,
) string {
	if c == nil || !*bootUnitEnabled {
		return ""
	}
	setupCtx, cancel := context.WithTimeout(ctx, bootUnitSetupTimeout)
	defer cancel()
	nodeUID, err := maybeSetupBootUnit(setupCtx, c, nodeName, journal,
		detectOnly, *bootUnitEnabled, *bootUnitTimeoutFlag)
	if err != nil {
		log.Error(err, "BlockPerNode boot unit setup failed; continuing with degraded rejoin protection")
		return ""
	}
	return nodeUID
}

// startBlockPerNodeRejoin starts the release loop that uncordons a keyed
// boot-unit cordon after sustained healthy storage with no remediation CR.
//
// The release identity is the boot unit's enrollment binding - the UID bound
// with a durable journal write when the unit was enrolled - and never a
// name-based Node lookup, which could hand the releaser a replacement Node's
// UID and let it uncordon a cordon that was never placed for that Node. A
// missing binding postpones the release until enroll re-establishes it.
func startBlockPerNodeRejoin(
	ctx context.Context,
	c client.Client,
	nodeName string,
	journal *bootunit.Journal,
	enrolledNodeUID string,
	enroll func() string,
	status func() blockpernode.ProbeStatus,
	log logr.Logger,
) {
	if c == nil || !*bootUnitEnabled {
		return
	}
	var armingClearer blockpernode.ArmingClearer
	if journal != nil {
		armingClearer = journal
	}
	releaser := &blockpernode.RejoinReleaser{
		Client: c, NodeName: nodeName, NodeUID: enrolledNodeUID,
		Journal: armingClearer, RecoveryPeriod: *autonomousRebootRecoveryPeriodFlag,
		BootID: currentHostBootID,
		HealthyFor: func() (time.Duration, bool) {
			st := status()
			if !st.Healthy || st.HealthySince.IsZero() {
				return 0, false
			}
			healthyFor := time.Since(st.HealthySince)
			if healthyFor < 0 {
				return 0, true
			}
			return healthyFor, true
		},
		Log: log,
	}
	go runBlockPerNodeRejoinLoop(ctx, releaser, enroll, rejoinLoopInterval, log)
}

// rejoinLoopInterval is the rejoin release cadence. A cycle that cannot
// release leaves the state for the next tick to redo.
const rejoinLoopInterval = 30 * time.Second

// runBlockPerNodeRejoinLoop releases the boot unit's keyed cordon after
// sustained healthy storage when no remediation CR claimed the Node. A node
// without a verified enrollment binding retries the enrollment instead: the
// release cannot act on identity it cannot show, and the enrollment is what
// re-establishes it.
func runBlockPerNodeRejoinLoop(
	ctx context.Context,
	releaser *blockpernode.RejoinReleaser,
	enroll func() string,
	interval time.Duration,
	log logr.Logger,
) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if releaser.NodeUID == "" && enroll != nil {
				if uid := enroll(); uid != "" {
					releaser.NodeUID = uid
					log.Info("Re-established the boot unit enrollment binding for the rejoin release")
				}
			}
			released, err := releaser.Release(ctx)
			if err != nil {
				log.Error(err, "Cannot evaluate the BlockPerNode rejoin-cordon release; retrying")
				continue
			}
			if released {
				log.Info("Released the boot unit's cordon after a healthy rejoin with no remediation CR")
				return
			}
		}
	}
}

// serveBlockPerNodeMetrics registers the BlockPerNode-relevant metrics and
// serves the Prometheus endpoint. The shared-mode path starts its server via
// SBRAgent.initMetrics; BlockPerNode returns from main before that agent
// exists, so without this the resumed-decisions counter is
// incremented but cannot be scraped.
func serveBlockPerNodeMetrics(log logr.Logger) {
	metricsOnce.Do(func() {
		prometheus.MustRegister(rebootDecisionsResumedCounter)
	})
	port := *metricsPort
	addr := fmt.Sprintf(":%d", port)
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	server := &http.Server{Addr: addr, Handler: mux}
	go func() {
		log.Info("Starting Prometheus metrics server", "port", port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Error(err, "Metrics server failed", "port", port)
		}
	}()
}

// bpnConfigEventReporter returns a best-effort reporter that publishes an
// Event on the agent's SBR configuration object (a resumed decision
// and a budget refusal must be visible without host access). The Event is
// constructed explicitly with both namespaces set - a plain recorder derives
// an unusable namespace from some objects (see the Node-event transport fix
// in #205).
func bpnConfigEventReporter(
	c client.Client, configName, namespace string, log logr.Logger,
) func(eventType, reason, message string) {
	if c == nil || configName == "" || namespace == "" {
		return func(eventType, reason, message string) {}
	}
	return func(eventType, reason, message string) {
		event := &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{
				GenerateName: strings.ToLower(reason) + "-",
				Namespace:    namespace,
			},
			InvolvedObject: corev1.ObjectReference{
				Kind:       "StorageBasedRemediationConfig",
				Name:       configName,
				Namespace:  namespace,
				APIVersion: v1alpha1.GroupVersion.String(),
			},
			Reason:         reason,
			Message:        message,
			Type:           eventType,
			Source:         corev1.EventSource{Component: "sbr-agent"},
			FirstTimestamp: metav1.Now(),
			LastTimestamp:  metav1.Now(),
			Count:          1,
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := c.Create(ctx, event); err != nil {
				log.Error(err, "Cannot publish the agent configuration event", "reason", reason)
			}
		}()
	}
}

// probeOpenReporter emits one event when the probe open failure reason changes.
// It never sets the storage condition: a missing or unattached probe is a
// configuration or CSI problem, and rebooting the node does not fix it.
type probeOpenReporter struct {
	publish    agentEventReporter
	nodeName   string
	devicePath string
	lastReason string
}

func (r *probeOpenReporter) report(reason string, err error) {
	if reason == r.lastReason {
		return
	}
	r.lastReason = reason
	r.publish.warning(reason,
		fmt.Sprintf("BlockPerNode probe for %s at %s is unavailable: %v", r.nodeName, r.devicePath, err))
}

// recovered reports the end of an open-failure streak. The observation
// writer cannot do it: it only emits recovery after observing a failure of
// its own, and a fresh writer starts with empty event state.
func (r *probeOpenReporter) recovered() {
	if r.lastReason == "" {
		return
	}
	r.lastReason = ""
	r.publish.normal("ProbeRecovered",
		fmt.Sprintf("BlockPerNode probe for %s at %s is available again", r.nodeName, r.devicePath))
}

// runAgentObservationLoop publishes the local storage condition independently
// of probe I/O, journal writes and watchdog feeds. It watches its own Node so
// stable probes in agreement with the Node cause no health GETs or PATCHes.
// A failed API call is retried without cancelling the probe or the watchdog,
// and an agent that starts without API access keeps probing until the watch
// can sync.
func runAgentObservationLoop(
	ctx context.Context,
	c client.Client,
	nodeName string,
	producer sbdprotocol.Producer,
	interval, publishTimeout time.Duration,
	maxFailures int,
	status func() blockpernode.ProbeStatus,
	// committed reports whether the reset was committed for this boot. Once
	// it returns true the writer never clears the storage condition: the
	// cluster already holds the evidence that led to the reset.
	committed func() bool,
	events func(eventType, reason, message string),
	log logr.Logger,
) {
	if publishTimeout <= 0 {
		publishTimeout = interval
	}
	// The writer may sleep for up to one interval of failure jitter before it
	// sends the patch, so the API deadline includes that delay.
	publishDeadline := publishTimeout + interval
	writer, err := blockpernode.NewAgentObservationWriter(
		c, nodeName, producer, maxFailures, interval, log)
	if err != nil {
		log.Error(err, "Cannot start BlockPerNode storage condition writer")
		return
	}
	writer.Events = events
	store := &blockpernode.OwnNodeStore{}
	writer.NodeSource = store
	trigger := make(chan struct{}, 1)
	notify := func() {
		select {
		case trigger <- struct{}{}:
		default:
		}
	}
	watchSupported := false
	if _, ok := c.(client.WithWatch); ok {
		watchSupported = true
		go func() {
			for {
				if err := blockpernode.WatchOwnNode(ctx, c, nodeName, store, notify); err == nil {
					return
				} else if ctx.Err() == nil {
					log.Error(err, "Own Node watch unavailable; retrying without blocking the probe")
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(interval):
				}
			}
		}()
	} else {
		// A client without watch support cannot meet the zero-GET contract.
		// Keep the old periodic-read behaviour rather than going silent.
		writer.NodeSource = nil
		log.Info("Client does not support watch; publishing on every interval")
	}
	publish := func() bool {
		if committed != nil && committed() {
			// The reset is committed: the condition stays for the rest of
			// this boot and no observation may clear it.
			return true
		}
		if watchSupported && store.Current() == nil {
			// The watch has not delivered the Node yet, or the Node is gone.
			// Do not fall back to a GET on every tick while the API is down.
			// This also holds back the probe reason events, which are emitted
			// from inside Publish: they describe the probe, but they share the
			// publication path so a not-yet-synced watch delays them too. The
			// watch normally syncs in well under one interval, and while the
			// API is unreachable no event could be delivered anyway.
			return true
		}
		// Bound the Node read and patch so a stalled API request cannot block
		// every later publication. The watch keeps the parent context.
		publishCtx, cancel := context.WithTimeout(ctx, publishDeadline)
		err := writer.Publish(publishCtx, status)
		cancel()
		if err != nil && ctx.Err() == nil {
			log.Error(err, "Publish BlockPerNode storage condition")
		}
		return err == nil
	}
	if !watchSupported {
		publish()
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var lastSignature string
	for {
		select {
		case <-ctx.Done():
			return
		case <-trigger:
			if publish() {
				lastSignature = probeStatusSignature(status())
			} else {
				// Retry on the next tick even when the probe result is
				// unchanged. A failed Node update must not wait for a new
				// probe transition or watch event.
				lastSignature = ""
			}
		case <-ticker.C:
			if !watchSupported {
				publish()
				continue
			}
			signature := probeStatusSignature(status())
			if signature != lastSignature {
				if publish() {
					lastSignature = signature
				} else {
					lastSignature = ""
				}
			}
		}
	}
}

// probeStatusSignature covers the fields that can require a publication. It
// deliberately excludes timestamps so a stable probe does not trigger writes.
func probeStatusSignature(status blockpernode.ProbeStatus) string {
	return fmt.Sprintf("%t|%d|%s|%s|%d|%d|%d",
		status.Healthy, status.Failures, status.Reason,
		status.LastError, status.Sequence, status.Submitted, status.Completed)
}

// blockPerNodePetInterval derives the watchdog feed interval from the
// discovered timeout and enforces the shared startup safety margin: the
// timeout must be at least three minimum pet intervals.
func blockPerNodePetInterval(timeout time.Duration) (time.Duration, error) {
	if timeout < agent.MinWatchdogTimeout {
		return 0, fmt.Errorf("watchdog timeout %s is below the minimum %s", timeout, agent.MinWatchdogTimeout)
	}
	petInterval := timeout / agent.PetIntervalMultiple
	if petInterval < agent.MinPetInterval {
		petInterval = agent.MinPetInterval
	}
	return petInterval, nil
}

func readBootID() uuid.UUID {
	raw, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err == nil {
		if id, err := uuid.Parse(strings.TrimSpace(string(raw))); err == nil {
			return id
		}
	}
	return uuid.New()
}
