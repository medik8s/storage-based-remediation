/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"sync"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	medik8sv1alpha1 "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
)

// cleanupScanRegistry tracks the cleanup scans that are in flight, so a
// watch event that invalidates a scan can cancel it at once. Entries are
// keyed by the remediation CR UID; a cancellation callback never changes a
// Node or removes a finalizer: it only ends the scan's context, and the
// reconcile that owned the scan reacts by reading live state.
type cleanupScanRegistry struct {
	mu      sync.Mutex
	entries map[types.UID]cleanupScanEntry
}

// cleanupScanEntry is one registered scan.
type cleanupScanEntry struct {
	key       types.NamespacedName
	configUID types.UID
	cancel    context.CancelFunc
}

func newCleanupScanRegistry() *cleanupScanRegistry {
	return &cleanupScanRegistry{entries: map[types.UID]cleanupScanEntry{}}
}

// register records the scan and returns how to remove it.
func (r *cleanupScanRegistry) register(
	crUID types.UID, key types.NamespacedName, configUID types.UID, cancel context.CancelFunc,
) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.entries[crUID] = cleanupScanEntry{key: key, configUID: configUID, cancel: cancel}
}

// unregister removes the scan entry. It is a no-op when the scan already
// ended, including after a cancellation pass removed the entry.
func (r *cleanupScanRegistry) unregister(crUID types.UID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.entries, crUID)
}

// cancelForCR cancels the scan of the CR with the UID, when one is running.
func (r *cleanupScanRegistry) cancelForCR(crUID types.UID) {
	r.mu.Lock()
	entry, found := r.entries[crUID]
	r.mu.Unlock()
	if found && entry.cancel != nil {
		entry.cancel()
	}
}

// cancelForConfig cancels every scan bound to the configuration with the UID.
func (r *cleanupScanRegistry) cancelForConfig(configUID types.UID) {
	r.mu.Lock()
	var entries []cleanupScanEntry
	for uid, entry := range r.entries {
		if entry.configUID == configUID {
			entries = append(entries, entry)
			delete(r.entries, uid)
		}
	}
	r.mu.Unlock()
	for _, entry := range entries {
		if entry.cancel != nil {
			entry.cancel()
		}
	}
}

// setupBlockPerNodeCleanupWatches adds the BlockPerNode-only watch wiring:
// remediation CRs through a handler that also cancels affected scans, the
// configurations that bound them, and the Nodes that carry them. Watch
// handlers schedule reconciliation; live reads inside the reconcile make
// every decision. Outside BlockPerNode the controller keeps its shared-mode
// watches untouched.
func (r *SBRRemediationReconciler) setupBlockPerNodeCleanupWatches(
	mgr ctrl.Manager, blder *builder.Builder,
) error {
	// The bound-request indexes let the configuration and Node handlers
	// select reconciliation keys from the manager's cache alone.
	for field, extract := range map[string]func(*medik8sv1alpha1.StorageBasedRemediation) []string{
		"status.configUID": func(sbr *medik8sv1alpha1.StorageBasedRemediation) []string {
			return []string{string(sbr.Status.ConfigUID)}
		},
		"status.nodeUID": func(sbr *medik8sv1alpha1.StorageBasedRemediation) []string {
			return []string{string(sbr.Status.NodeUID)}
		},
	} {
		if err := mgr.GetFieldIndexer().IndexField(context.Background(),
			&medik8sv1alpha1.StorageBasedRemediation{}, field,
			func(object client.Object) []string {
				return extract(object.(*medik8sv1alpha1.StorageBasedRemediation))
			}); err != nil {
			return err
		}
	}

	// The remediation request itself: enqueue like the default handler, and
	// also cancel the scan that events invalidated.
	blder.Watches(&medik8sv1alpha1.StorageBasedRemediation{}, r.cleanupRequestHandler())

	// The bound configuration: cancel its scans when it stops permitting this
	// policy, and enqueue the requests that are bound to it.
	blder.Watches(&medik8sv1alpha1.StorageBasedRemediationConfig{},
		handler.EnqueueRequestsFromMapFunc(r.mapConfigEvent), builder.WithPredicates(configPermitsCleanupChange{}))

	// The target Nodes: enqueue the requests that name the Node or are bound
	// to its UID. The reconcile re-checks everything live before it acts.
	blder.Watches(&corev1.Node{}, handler.EnqueueRequestsFromMapFunc(r.mapNodeEvent))
	return nil
}

// cleanupRequestHandler enqueues the request that changed, and cancels the
// scan that the change invalidated. The reporting annotation alone cancels
// nothing: it cannot change cleanup eligibility.
func (r *SBRRemediationReconciler) cleanupRequestHandler() handler.EventHandler {
	return handler.Funcs{
		CreateFunc: func(_ context.Context, e event.CreateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueRequest(q, e.Object)
		},
		UpdateFunc: func(ctx context.Context, e event.UpdateEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueRequest(q, e.ObjectNew)
			r.cancelScanOnChange(e.ObjectOld, e.ObjectNew)
			log.FromContext(ctx).V(1).Info("BlockPerNode request event", "request", nameOf(e.ObjectNew))
		},
		DeleteFunc: func(_ context.Context, e event.DeleteEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueRequest(q, e.Object)
			if sbr, ok := e.Object.(*medik8sv1alpha1.StorageBasedRemediation); ok {
				r.cleanupScans.cancelForCR(sbr.UID)
			}
		},
		GenericFunc: func(_ context.Context, e event.GenericEvent, q workqueue.TypedRateLimitingInterface[reconcile.Request]) {
			enqueueRequest(q, e.Object)
		},
	}
}

func enqueueRequest(q workqueue.TypedRateLimitingInterface[reconcile.Request], object client.Object) {
	if object == nil {
		return
	}
	q.Add(reconcile.Request{NamespacedName: types.NamespacedName{
		Namespace: object.GetNamespace(), Name: object.GetName(),
	}})
}

func nameOf(object client.Object) types.NamespacedName {
	if object == nil {
		return types.NamespacedName{}
	}
	return types.NamespacedName{Namespace: object.GetNamespace(), Name: object.GetName()}
}

// cancelScanOnChange cancels the scan of a request whose live state removed
// its cleanup eligibility: deletion, a moved target, a lost finalizer, a
// changed saved binding or acceptance, a changed confirmation time, or a new
// terminal result. The reporting annotation is excluded on purpose.
func (r *SBRRemediationReconciler) cancelScanOnChange(oldObject, newObject client.Object) {
	oldRequest, okOld := oldObject.(*medik8sv1alpha1.StorageBasedRemediation)
	newRequest, okNew := newObject.(*medik8sv1alpha1.StorageBasedRemediation)
	if !okOld || !okNew || oldRequest.UID != newRequest.UID {
		// A replacement destroyed the old request's identity, including the
		// delete-and-recreate case that a watch reports as one update. The
		// running scan is registered under the OLD UID, so that UID is the
		// one the cancellation must reach. The new UID is cancelled as well:
		// a scan that an earlier reconcile of the replacement registered
		// also observes the replacement.
		if okOld {
			r.cleanupScans.cancelForCR(oldRequest.UID)
		}
		if okNew && oldRequest.UID != newRequest.UID {
			r.cleanupScans.cancelForCR(newRequest.UID)
		}
		return
	}
	switch {
	case !newRequest.DeletionTimestamp.IsZero(),
		targetNodeName(oldRequest) != targetNodeName(newRequest),
		hasFinalizer(oldRequest) && !hasFinalizer(newRequest),
		oldRequest.Status.NodeUID != newRequest.Status.NodeUID,
		oldRequest.Status.ConfigUID != newRequest.Status.ConfigUID,
		!sameAcceptedCondition(oldRequest, newRequest),
		!equalTimes(oldRequest.Status.OOSConfirmedAt, newRequest.Status.OOSConfirmedAt),
		!sameTerminalResult(oldRequest, newRequest):
		r.cleanupScans.cancelForCR(newRequest.UID)
	}
}

func hasFinalizer(sbr *medik8sv1alpha1.StorageBasedRemediation) bool {
	for _, finalizer := range sbr.Finalizers {
		if finalizer == SBRRemediationFinalizer {
			return true
		}
	}
	return false
}

// sameAcceptedCondition compares the acceptance facts that OOS eligibility
// depends on: presence, status, and transition time.
func sameAcceptedCondition(a, b *medik8sv1alpha1.StorageBasedRemediation) bool {
	return sameConditionFacts(
		a.GetCondition(medik8sv1alpha1.SBRRemediationConditionAccepted),
		b.GetCondition(medik8sv1alpha1.SBRRemediationConditionAccepted))
}

// sameTerminalResult compares the presence and facts of the terminal result.
func sameTerminalResult(a, b *medik8sv1alpha1.StorageBasedRemediation) bool {
	return sameConditionFacts(
		a.GetCondition(medik8sv1alpha1.SBRRemediationConditionSucceeded),
		b.GetCondition(medik8sv1alpha1.SBRRemediationConditionSucceeded)) &&
		sameConditionFacts(
			a.GetCondition(medik8sv1alpha1.SBRRemediationConditionFencingSucceeded),
			b.GetCondition(medik8sv1alpha1.SBRRemediationConditionFencingSucceeded))
}

func sameConditionFacts(a, b *metav1.Condition) bool {
	switch {
	case a == nil || b == nil:
		return a == nil && b == nil
	default:
		return a.Status == b.Status && a.Reason == b.Reason &&
			a.LastTransitionTime.Equal(&b.LastTransitionTime)
	}
}

func equalTimes(a, b *metav1.Time) bool {
	presentA, presentB := a != nil, b != nil
	if presentA != presentB {
		return false
	}
	return !presentA || a.Equal(b)
}

// configPermitsCleanupChange passes configuration events that can change
// whether this policy may act: entering detect-only mode, starting deletion,
// or leaving BlockPerNode mode.
type configPermitsCleanupChange struct{}

func (configPermitsCleanupChange) Create(_ event.CreateEvent) bool   { return false }
func (configPermitsCleanupChange) Delete(_ event.DeleteEvent) bool   { return true }
func (configPermitsCleanupChange) Update(e event.UpdateEvent) bool   { return true }
func (configPermitsCleanupChange) Generic(_ event.GenericEvent) bool { return false }

// mapConfigEvent cancels the scans bound to a configuration that no longer
// permits this policy, and enqueues every request bound to it. The events
// only trigger reconciliation: every action re-checks live state.
func (r *SBRRemediationReconciler) mapConfigEvent(
	ctx context.Context, object client.Object,
) []reconcile.Request {
	config, ok := object.(*medik8sv1alpha1.StorageBasedRemediationConfig)
	if !ok || r.cleanupScans == nil {
		return nil
	}
	r.cleanupScans.cancelForConfig(config.UID)

	var bound medik8sv1alpha1.StorageBasedRemediationList
	if err := r.List(ctx, &bound, client.MatchingFields{"status.configUID": string(config.UID)}); err != nil {
		log.FromContext(ctx).Error(err, "BlockPerNode configuration event: cannot list bound requests")
		return nil
	}
	requests := make([]reconcile.Request, 0, len(bound.Items))
	for i := range bound.Items {
		requests = append(requests, reconcile.Request{NamespacedName: types.NamespacedName{
			Namespace: bound.Items[i].Namespace, Name: bound.Items[i].Name,
		}})
	}
	return requests
}

// mapNodeEvent enqueues the requests whose target name or saved Node UID
// selects the Node that changed. The cached list only selects reconciliation
// keys; the reconcile reads the live Node before it decides anything.
func (r *SBRRemediationReconciler) mapNodeEvent(
	ctx context.Context, object client.Object,
) []reconcile.Request {
	node, ok := object.(*corev1.Node)
	if !ok {
		return nil
	}
	var requests medik8sv1alpha1.StorageBasedRemediationList
	if err := r.List(ctx, &requests); err != nil {
		log.FromContext(ctx).Error(err, "BlockPerNode Node event: cannot list requests")
		return nil
	}
	mapped := make([]reconcile.Request, 0, len(requests.Items))
	for i := range requests.Items {
		sbr := &requests.Items[i]
		if targetNodeName(sbr) == node.Name || (node.UID != "" && sbr.Status.NodeUID == node.UID) {
			mapped = append(mapped, reconcile.Request{NamespacedName: types.NamespacedName{
				Namespace: sbr.Namespace, Name: sbr.Name,
			}})
		}
	}
	return mapped
}
