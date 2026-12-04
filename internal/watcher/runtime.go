package watcher

import (
	"context"
	"sync"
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
	PodUID     types.UID
	Nodes      *NodeState
	Client     client.Client
	Log        logr.Logger
	openDevice func(string) (probeDevice, error)
}

func (r *Runtime) Run(ctx context.Context) {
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
		go func() { defer workers.Done(); r.runTarget(ctx, target) }()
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

// readDevice owns the handle so cancellation cannot close it during an open or a read.
func (r *Runtime) readDevice(ctx context.Context, path string, requests <-chan chan<- readResult) {
	open := r.openDevice
	if open == nil {
		open = func(path string) (probeDevice, error) {
			return blockpernode.OpenDevice(path, false)
		}
	}
	var device probeDevice
	defer func() {
		if device != nil {
			_ = device.Close()
		}
	}()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case result := <-requests:
			if device == nil {
				handle, err := open(path)
				if err != nil {
					result <- readResult{err: err, openFailed: true, completed: time.Now()}
					continue
				}
				device = handle
				if ctx.Err() != nil {
					return
				}
			}
			frame, err := device.Read()
			result <- readResult{frame: frame, err: err, completed: time.Now()}
		}
	}
}

func (r *Runtime) runTarget(ctx context.Context, target blockpernode.WatcherTarget) {
	timing := *target.Timing
	ticker := time.NewTicker(timing.ProbeInterval.Duration)
	defer ticker.Stop()
	var evidence Evidence
	var observed *corev1.Node
	var observedSince time.Time
	var epoch uint64
	var result <-chan readResult
	var deadline <-chan time.Time
	var timer *time.Timer
	var deadlineAt time.Time
	var readEpoch uint64
	var readNode *corev1.Node
	late := false
	requests := make(chan chan<- readResult, 1)
	deviceDone := make(chan struct{})
	go func() {
		defer close(deviceDone)
		r.readDevice(ctx, target.Probe.DevicePath, requests)
	}()
	defer func() {
		if timer != nil {
			timer.Stop()
		}
		if result == nil {
			<-deviceDone
		}
	}()
	refresh := func() *corev1.Node {
		node, currentEpoch, available := r.Nodes.Snapshot(target.Name)
		if !available || !r.Assignment.Matches(node, target, r.PodUID) {
			evidence.Reset("StateUnavailable")
			observed, epoch, observedSince = nil, currentEpoch, time.Time{}
			return nil
		}
		if observedSince.IsZero() || epoch != currentEpoch || !blockpernode.SameStorageState(observed, node) {
			evidence.Reset("NodeStateChanged")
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
		ch := make(chan readResult, 1)
		result = ch
		deadlineAt, late = time.Now().Add(timing.ReadDeadline()), false
		readEpoch, readNode = epoch, observed
		timer = time.NewTimer(timing.ReadDeadline())
		deadline = timer.C
		requests <- ch
	}
	handleSample := func(sample readResult) {
		result = nil
		timer.Stop()
		deadline = nil
		if sample.err != nil {
			reason, message := "ReadError", "Probe read failed"
			if sample.openFailed {
				reason, message = "OpenError", "Probe open failed"
			}
			evidence.Reset(reason)
			r.Log.Error(sample.err, message, "target", target.Name, "devicePath", target.Probe.DevicePath)
			return
		}
		if late || sample.completed.After(deadlineAt) {
			evidence.Reset("LateRead")
			return
		}
		node := refresh()
		if node == nil {
			return
		}
		if readEpoch != epoch || !blockpernode.SameStorageState(readNode, observed) {
			evidence.Reset("NodeStateChangedDuringRead")
			return
		}
		order, ok := blockpernode.CurrentOrder(node)
		if !ok || sample.frame.Producer != order.Writer.Producer {
			evidence.Reset("WriterChanged")
			return
		}
		status, reason := evidence.Observe(sample.completed, sample.frame.CompletedSequence, timing, blockpernode.Condition(observed))
		if evidence.Classification == "Expired" && order.NewFailure(sample.frame.Sequence) {
			status, reason = corev1.ConditionTrue, "HeartbeatTimeout"
		}
		r.Log.V(1).Info("Target state", "target", target.Name,
			"classification", evidence.Classification, "reason", evidence.Reason,
			"sequence", sample.frame.Sequence, "completedSequence", sample.frame.CompletedSequence)
		if status != "" {
			r.transition(ctx, target, node, epoch, status, reason, sample.completed, sample.frame)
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
				late, deadline = true, nil
				evidence.Reset("ReadTimeout")
				r.Log.Info("Target state", "target", target.Name, "classification", evidence.Classification, "reason", evidence.Reason)
			}
		}
	}
}

func (r *Runtime) transition(ctx context.Context, target blockpernode.WatcherTarget, observed *corev1.Node, epoch uint64, status corev1.ConditionStatus, reason string, sampled time.Time, frame sbdprotocol.PerNodeHeartbeat) {
	order, ok := blockpernode.CurrentOrder(observed)
	if !ok || order.Writer.Producer != frame.Producer {
		return
	}
	sequence := frame.CompletedSequence
	if status == corev1.ConditionTrue {
		sequence = frame.Sequence
	}
	if !order.Accepts(status, sequence) {
		return
	}
	candidate := observed
	for {
		current, currentEpoch, available := r.Nodes.Snapshot(target.Name)
		remaining := target.Timing.Gap() - time.Since(sampled)
		if remaining <= 0 || !available || currentEpoch != epoch || !r.Assignment.Matches(current, target, r.PodUID) || !blockpernode.SameStorageState(observed, current) {
			return
		}
		if condition := blockpernode.Condition(current); condition != nil && condition.Status == status && (status != corev1.ConditionTrue || !order.NewFailure(sequence)) {
			return
		}
		attempt, cancel := context.WithTimeout(ctx, min(target.Timing.ProbeInterval.Duration, remaining))
		if candidate == nil {
			candidate = current
		}
		previous := blockpernode.Condition(candidate)
		// The sample completion limits evidence age. The patch attempt supplies the transition time.
		err := blockpernode.PatchWatcherObservation(attempt, r.Client, candidate.DeepCopy(), status, reason, time.Now(), sequence)
		cancel()
		if err == nil {
			if previous == nil || previous.Status != status {
				r.Log.Info("Storage condition changed", "target", target.Name, "status", status, "reason", reason)
			}
			return
		}
		remaining = target.Timing.Gap() - time.Since(sampled)
		if remaining <= 0 {
			return
		}
		live := &corev1.Node{}
		getCtx, getCancel := context.WithTimeout(ctx, min(target.Timing.ProbeInterval.Duration, remaining))
		err = r.Client.Get(getCtx, types.NamespacedName{Name: target.Name}, live)
		getCancel()
		if err != nil {
			r.Nodes.Invalidate()
			return
		}
		condition := blockpernode.Condition(live)
		if !r.Assignment.Matches(live, target, r.PodUID) || blockpernode.AgentObservation(observed) != blockpernode.AgentObservation(live) {
			return
		}
		if condition != nil && condition.Status == status && (status != corev1.ConditionTrue || !order.NewFailure(sequence)) {
			return
		}
		if !blockpernode.SameStorageState(observed, live) {
			return
		}
		// A live read resolves a failed response without changing the sample time.
		candidate = live
		select {
		case <-ctx.Done():
			return
		case <-time.After(min(100*time.Millisecond, remaining)):
		}
	}
}
