package watcher

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

const storageVisibilityAllowance = time.Second

type probeDevice interface {
	Read() (sbdprotocol.PerNodeHeartbeat, error)
	Close() error
}

type Runtime struct {
	Assignment blockpernode.WatcherTargets
	PodKey     client.ObjectKey
	PodUID     types.UID
	Nodes      *NodeState
	Client     client.Client
	Log        logr.Logger
	openDevice func(string) (probeDevice, error)
}

func (r *Runtime) Run(ctx context.Context) {
	var receipts *readReceipts
	if r.PodKey.Name != "" && r.PodKey.Namespace != "" {
		receipts = &readReceipts{pending: make(chan readReceipt, 2)}
		publishCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		go r.publishReadReceipts(publishCtx, receipts.pending)
	}
	var workers sync.WaitGroup
	for _, target := range r.Assignment.Targets {
		if target.Probe == nil || target.Timing == nil {
			reason := "ProbeUnavailable"
			if target.Timing == nil {
				reason = "TimingUnknown"
			}
			r.Log.Info("Target state", "target", target.Name, "classification", "Unknown", "reason", reason)
			continue
		}
		workers.Add(1)
		go func() { defer workers.Done(); r.runTarget(ctx, target, receipts) }()
	}
	workers.Wait()
}

type readResult struct {
	frame      sbdprotocol.PerNodeHeartbeat
	err        error
	openFailed bool
	completed  time.Time
}

type readEvent int

const (
	readStopped readEvent = iota
	readCompleted
	readPoll
	readDeadline
)

func waitReadEvent(ctx context.Context, polls, deadline <-chan time.Time, results <-chan readResult) (readEvent, *readResult) {
	var event readEvent
	select {
	case <-ctx.Done():
		return readStopped, nil
	case <-polls:
		event = readPoll
	case <-deadline:
		event = readDeadline
	case sample := <-results:
		return readCompleted, &sample
	}
	// A poll or timer can be ready at the same time as the result.
	select {
	case sample := <-results:
		return event, &sample
	default:
		return event, nil
	}
}

const maxInFlightReads = 2

// readOnce owns one device handle for one read attempt. The handle is closed
// after the read returns. A blocked read leaves one goroutine and handle behind;
// maxInFlightReads bounds that cost while allowing a fresh attempt after a
// timeout.
func (r *Runtime) readOnce(ctx context.Context, path string, result chan<- readResult) {
	open := r.openDevice
	if open == nil {
		open = func(path string) (probeDevice, error) {
			return blockpernode.OpenDevice(path, false)
		}
	}
	if ctx.Err() != nil {
		return
	}
	device, err := open(path)
	if err != nil {
		result <- readResult{err: err, openFailed: true, completed: time.Now()}
		return
	}
	defer func() { _ = device.Close() }()
	frame, err := device.Read()
	result <- readResult{frame: frame, err: err, completed: time.Now()}
}

func (r *Runtime) runTarget(ctx context.Context, target blockpernode.WatcherTarget, receipts *readReceipts) {
	timing := *target.Timing
	ticker := time.NewTicker(timing.ProbeInterval.Duration)
	defer ticker.Stop()
	var evidence Evidence
	var lastHeartbeat sbdprotocol.PerNodeHeartbeat
	var acceptedProducer sbdprotocol.Producer
	var missedDeadlines int
	var observed *corev1.Node
	var observedSince time.Time
	var epoch uint64
	var result <-chan readResult
	var deadline <-chan time.Time
	var timer *time.Timer
	var nextMissAt time.Time
	var readEpoch uint64
	var readNode *corev1.Node
	var loggedAssignment blockpernode.HeartbeatAssignment
	var loggedProducer sbdprotocol.Producer
	late := false
	var inFlight atomic.Int32
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	resetEvidence := func(reason string) {
		evidence.Reset(reason)
		lastHeartbeat = sbdprotocol.PerNodeHeartbeat{}
		acceptedProducer = sbdprotocol.Producer{}
		missedDeadlines = 0
	}
	refresh := func() *corev1.Node {
		node, currentEpoch, available := r.Nodes.Snapshot(target.Name)
		if !available || !r.Assignment.Matches(node, target, r.PodUID) {
			resetEvidence("StateUnavailable")
			observed, epoch, observedSince = nil, currentEpoch, time.Time{}
			return nil
		}
		if observedSince.IsZero() || epoch != currentEpoch || !blockpernode.SameStorageState(observed, node) {
			resetEvidence("NodeStateChanged")
			observedSince = time.Now()
		}
		observed, epoch = node, currentEpoch
		return node
	}
	startRead := func() {
		if refresh() == nil {
			return
		}
		if time.Since(observedSince) <= storageVisibilityAllowance {
			return
		}
		if result != nil {
			evidence.Reset("SkippedPoll")
			return
		}
		if inFlight.Load() >= maxInFlightReads {
			evidence.Reset("ReadBacklog")
			return
		}
		ch := make(chan readResult, 1)
		result = ch
		nextMissAt, late = time.Now().Add(timing.ReadDeadline()), false
		readEpoch, readNode = epoch, observed
		timer = time.NewTimer(time.Until(nextMissAt))
		deadline = timer.C
		inFlight.Add(1)
		go func() {
			defer inFlight.Add(-1)
			r.readOnce(ctx, target.Probe.DevicePath, ch)
		}()
	}
	recordMisses := func(through time.Time) {
		late = true
		evidence.Reset("ReadTimeout")
		node := refresh()
		if node == nil || readEpoch != epoch || lastHeartbeat.Sequence == 0 {
			return
		}
		// A blocked read misses its first deadline and one more deadline per probe interval.
		interval := timing.ProbeInterval.Duration
		additional := through.Sub(nextMissAt) / interval
		lastMiss := nextMissAt.Add(additional * interval)
		nextMissAt = lastMiss.Add(interval)
		missedDeadlines = min(timing.MaxConsecutiveFailures, missedDeadlines+1+int(additional))
		if missedDeadlines == timing.MaxConsecutiveFailures {
			evidence.Classification, evidence.Reason = "Expired", "ProbeReadTimeout"
			r.transition(ctx, target, node, epoch, corev1.ConditionTrue, "ProbeReadTimeout", lastMiss, lastHeartbeat)
		}
	}
	handleSample := func(sample readResult) {
		result = nil
		timer.Stop()
		deadline = nil
		if receipts != nil && !sample.openFailed {
			readSucceeded := sample.err == nil || errors.Is(sample.err, blockpernode.ErrHeartbeatDecode)
			receipts.record(r.Assignment.ConfigUID, target, sample.completed, readSucceeded)
		}
		if sample.completed.After(nextMissAt) {
			// A result queued exactly at a deadline meets that deadline.
			recordMisses(sample.completed.Add(-time.Nanosecond))
		}
		if sample.err != nil {
			reason, message := "ReadError", "Probe read failed"
			if sample.openFailed {
				reason, message = "OpenError", "Probe open failed"
			}
			resetEvidence(reason)
			r.Log.Error(sample.err, message, "target", target.Name,
				"claimName", target.Probe.ClaimName, "claimUID", target.Probe.ClaimUID,
				"devicePath", target.Probe.DevicePath)
			return
		}
		if late {
			evidence.Reset("LateRead")
			return
		}
		node := refresh()
		if node == nil {
			return
		}
		if readEpoch != epoch || !blockpernode.SameStorageState(readNode, observed) {
			resetEvidence("NodeStateChangedDuringRead")
			return
		}
		if sample.frame.Producer != acceptedProducer {
			resetEvidence("ProducerChanged")
			acceptedProducer = sample.frame.Producer
		}
		assignment := blockpernode.AssignedProbe(node)
		if assignment != loggedAssignment || sample.frame.Producer != loggedProducer {
			r.Log.Info("First heartbeat observed", "target", target.Name,
				"claimName", target.Probe.ClaimName, "claimUID", target.Probe.ClaimUID,
				"devicePath", target.Probe.DevicePath, "assignmentGeneration", assignment.Generation,
				"bootID", sample.frame.Producer.BootID, "incarnation", sample.frame.Producer.Incarnation,
				"sequence", sample.frame.Sequence, "completedSequence", sample.frame.CompletedSequence)
			loggedAssignment, loggedProducer = assignment, sample.frame.Producer
		}
		status, reason := evidence.Observe(sample.completed, sample.frame.CompletedSequence, timing, blockpernode.Condition(observed))
		if evidence.Classification == "Expired" {
			status, reason = corev1.ConditionTrue, "HeartbeatTimeout"
		}
		missedDeadlines = 0
		if evidence.baseline {
			lastHeartbeat = sample.frame
		} else {
			lastHeartbeat = sbdprotocol.PerNodeHeartbeat{}
		}
		r.Log.V(1).Info("Target state", "target", target.Name,
			"classification", evidence.Classification, "reason", evidence.Reason,
			"sequence", sample.frame.Sequence, "completedSequence", sample.frame.CompletedSequence)
		if status != "" {
			sampled := sample.completed
			if status == corev1.ConditionFalse {
				sampled = evidence.progress
			}
			if r.transition(ctx, target, node, epoch, status, reason, sampled, sample.frame) {
				evidence.RecoveryPersisted()
			}
		}
	}
	startRead()
	for {
		event, sample := waitReadEvent(ctx, ticker.C, deadline, result)
		if sample != nil {
			handleSample(*sample)
		}
		switch event {
		case readStopped:
			return
		case readPoll:
			startRead()
		case readDeadline:
			if sample == nil {
				recordMisses(nextMissAt)
				deadline = nil
				// Once the timeout count reaches the failure threshold, allow a
				// fresh attempt. Before that, keep the single pending read so a
				// blocked kernel operation is not multiplied on every interval.
				if missedDeadlines >= timing.MaxConsecutiveFailures {
					result = nil
					startRead()
				} else if lastHeartbeat.Sequence != 0 {
					timer.Reset(time.Until(nextMissAt))
					deadline = timer.C
				}
				r.Log.Info("Target state", "target", target.Name, "classification", evidence.Classification,
					"reason", evidence.Reason, "missedDeadlines", missedDeadlines)
			}
		}
	}
}

func (r *Runtime) transition(ctx context.Context, target blockpernode.WatcherTarget, observed *corev1.Node, epoch uint64, status corev1.ConditionStatus, reason string, sampled time.Time, frame sbdprotocol.PerNodeHeartbeat) bool {
	order, ok := blockpernode.CurrentOrder(observed)
	if !ok {
		return false
	}
	sequence := frame.CompletedSequence
	if status == corev1.ConditionTrue {
		sequence = frame.Sequence
	}
	if !order.Accepts(status, frame.Producer, sequence) {
		return false
	}
	candidate := observed
	for {
		current, currentEpoch, available := r.Nodes.Snapshot(target.Name)
		remaining := target.Timing.Gap() - time.Since(sampled)
		if remaining <= 0 || !available || currentEpoch != epoch || !r.Assignment.Matches(current, target, r.PodUID) || !blockpernode.SameStorageState(observed, current) {
			return false
		}
		if condition := blockpernode.Condition(current); condition != nil && condition.Status == status && (status != corev1.ConditionTrue || !order.NewFailure(frame.Producer, sequence)) {
			return true
		}
		attempt, cancel := context.WithTimeout(ctx, min(target.Timing.ProbeInterval.Duration, remaining))
		if candidate == nil {
			candidate = current
		}
		previous := blockpernode.Condition(candidate)
		// The sample completion limits evidence age and is the transition time;
		// a retry must not move LastTransitionTime to the retry clock.
		err := blockpernode.PatchWatcherObservation(attempt, r.Client, candidate.DeepCopy(), status, reason, sampled, frame.Producer, sequence)
		cancel()
		if err == nil {
			if previous == nil || previous.Status != status {
				r.Log.Info("Storage condition changed", "target", target.Name, "status", status, "reason", reason)
			}
			return true
		}
		remaining = target.Timing.Gap() - time.Since(sampled)
		if remaining <= 0 {
			return false
		}
		live := &corev1.Node{}
		getCtx, getCancel := context.WithTimeout(ctx, min(target.Timing.ProbeInterval.Duration, remaining))
		err = r.Client.Get(getCtx, types.NamespacedName{Name: target.Name}, live)
		getCancel()
		if err != nil {
			r.Nodes.Invalidate()
			return false
		}
		condition := blockpernode.Condition(live)
		if !r.Assignment.Matches(live, target, r.PodUID) || blockpernode.AgentObservation(observed) != blockpernode.AgentObservation(live) {
			return false
		}
		liveOrder, valid := blockpernode.CurrentOrder(live)
		if !valid {
			return false
		}
		if condition != nil && condition.Status == status && ((status == corev1.ConditionTrue && !liveOrder.NewFailure(frame.Producer, sequence)) || (status == corev1.ConditionFalse && liveOrder.CompletedProducer == frame.Producer && liveOrder.CompletedSequence >= sequence)) {
			return true
		}
		if !liveOrder.Accepts(status, frame.Producer, sequence) {
			return false
		}
		if !blockpernode.SameStorageState(observed, live) {
			return false
		}
		// A live read resolves a failed response without changing the sample time.
		candidate = live
		select {
		case <-ctx.Done():
			return false
		case <-time.After(min(100*time.Millisecond, remaining)):
		}
	}
}
