package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/go-logr/logr"
	"github.com/google/uuid"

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
			// A planned stop must disarm the watchdog through the verified
			// path (AGT-02): a bare close never counts as disarm. The feeder
			// has already stopped; the cancel defer below runs first.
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
				producer, interval, timeout, maxFailures, probe.Status, reportLifecycleEvent, log)
		}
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
