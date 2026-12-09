package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/medik8s/common/pkg/annotations"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	medik8sv1alpha1 "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/noderestrictions"
)

// errNoActiveAssignment means the Node has no active configuration assignment:
// the annotation is missing, unreadable, retiring, or recorded for another Node.
// The request can take no new action.
var errNoActiveAssignment = errors.New("the Node has no active configuration assignment")

// errBindingMismatch means the request is bound to another Node or configuration.
// The request can take no new action.
var errBindingMismatch = errors.New("the request is bound to another Node or configuration")

// errCannotAct means fresh reads show that the request can no longer change its Node.
var errCannotAct = errors.New("the request cannot act")

// reasonPeerConfirmedCordon is the Accepted reason a peer writes after it
// confirmed the cordon for an unaccepted request.
const reasonPeerConfirmedCordon = "PeerConfirmedCordon"

// reasonTargetConfirmedCordon is the Accepted reason the target writes after it
// confirmed the cordon of its own Node.
const reasonTargetConfirmedCordon = "TargetConfirmedCordon"

// pendingRequestRecheck is how often a waiting request checks whether the older
// request for its Node is gone. Its deletion raises no event for the waiting request.
const pendingRequestRecheck = 10 * time.Second

// isActiveRequest reports whether the request is the one allowed to act for its
// target Node. It considers every request for that Node in the cluster, in any
// namespace, and reports false while an older one exists. A request that is
// being deleted still counts as existing.
func (r *SBRRemediationReconciler) isActiveRequest(ctx context.Context,
	currentSbrCR *medik8sv1alpha1.StorageBasedRemediation) (bool, error) {
	var all medik8sv1alpha1.StorageBasedRemediationList
	if err := r.apiReader.List(ctx, &all); err != nil {
		return false, fmt.Errorf("failed to list StorageBasedRemediation resources: %w", err)
	}
	nodeName := targetNodeName(currentSbrCR)
	for i := range all.Items {
		otherSbrCR := &all.Items[i]
		if targetNodeName(otherSbrCR) == nodeName && isOlderRequest(otherSbrCR, currentSbrCR) {
			return false, nil
		}
	}
	return true, nil
}

// isOlderRequest orders requests by creationTimestamp, then by UID.
func isOlderRequest(a, b *medik8sv1alpha1.StorageBasedRemediation) bool {
	if !a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		return a.CreationTimestamp.Before(&b.CreationTimestamp)
	}
	return a.UID < b.UID
}

// SetBlockPerNode makes the reconciler handle requests in BlockPerNode mode.
// apiReader reads live objects before every write. nodeWriter changes the
// restrictions on Nodes.
func (r *SBRRemediationReconciler) SetBlockPerNode(apiReader client.Reader, nodeWriter noderestrictions.Writer) {
	r.blockPerNode = true
	r.apiReader = apiReader
	r.nodeWriter = nodeWriter
}

// getActiveAssignedConfig returns the live Node and the configuration that is
// actively assigned to it. The assignment comes from the Node's owner
// annotation: a missing, unreadable, or retiring record, or one that names
// another Node, gives errNoActiveAssignment.
func (r *SBRRemediationReconciler) getActiveAssignedConfig(
	ctx context.Context,
	nodeName string) (*corev1.Node, *medik8sv1alpha1.StorageBasedRemediationConfig, error) {
	node := &corev1.Node{}
	if err := r.apiReader.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
		return nil, nil, fmt.Errorf("failed to get node %s: %w", nodeName, err)
	}
	value, found := node.Annotations[blockpernode.OwnerAnnotation]
	if !found {
		return nil, nil, fmt.Errorf("%w: Node %q has no assigned StorageBasedRemediationConfig annotation", errNoActiveAssignment, nodeName)
	}
	owner, err := blockpernode.DecodeOwner(value)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: Node %q has invalid assigned StorageBasedRemediationConfig annotation: %v", errNoActiveAssignment, nodeName, err)
	}
	if owner.NodeUID != node.UID {
		return nil, nil, fmt.Errorf("%w: Node %q has UID %q, the assignment names %q",
			errNoActiveAssignment, nodeName, node.UID, owner.NodeUID)
	}
	if owner.Phase != blockpernode.Active {
		return nil, nil, fmt.Errorf("%w: Node %q assignment is %s", errNoActiveAssignment, nodeName, owner.Phase)
	}
	config, err := r.configByUID(ctx, owner.ConfigUID)
	if err != nil {
		return nil, nil, err
	}
	return node, config, nil
}

// bindRequest saves the Node UID and the configuration UID in the request status
// on first observation. Afterwards it only confirms that they did not change.
// A conflict is retried against fresh data.
func (r *SBRRemediationReconciler) bindRequest(
	ctx context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation, nodeUID, configUID types.UID,
) error {
	return r.retryOnConflict(ctx, remediation, func() error {
		return r.bindRequestOnce(ctx, remediation, nodeUID, configUID)
	})
}

// bindRequestOnce is one attempt of bindRequest. It writes nothing when the
// identities are already saved, and returns errBindingMismatch when they name
// another Node or configuration, leaving the saved values as they are.
func (r *SBRRemediationReconciler) bindRequestOnce(
	ctx context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation, nodeUID, configUID types.UID,
) error {
	status := &remediation.Status
	if status.NodeUID != "" && status.NodeUID != nodeUID {
		return fmt.Errorf("%w: saved Node UID %q, live Node UID %q", errBindingMismatch, status.NodeUID, nodeUID)
	}
	if status.ConfigUID != "" && status.ConfigUID != configUID {
		return fmt.Errorf("%w: saved configuration UID %q, assigned configuration UID %q",
			errBindingMismatch, status.ConfigUID, configUID)
	}
	if status.NodeUID == nodeUID && status.ConfigUID == configUID {
		return nil
	}

	// The patch carries the resourceVersion that was read, so a change in the
	// meantime fails with a conflict and the next reconcile reads fresh data.
	patch := client.MergeFromWithOptions(remediation.DeepCopy(), client.MergeFromWithOptimisticLock{})
	status.NodeUID = nodeUID
	status.ConfigUID = configUID
	return r.Status().Patch(ctx, remediation, patch)
}

// configByUID returns the configuration with the UID.
func (r *SBRRemediationReconciler) configByUID(
	ctx context.Context, uid types.UID,
) (*medik8sv1alpha1.StorageBasedRemediationConfig, error) {
	var configs medik8sv1alpha1.StorageBasedRemediationConfigList
	if err := r.apiReader.List(ctx, &configs); err != nil {
		return nil, fmt.Errorf("list configurations: %w", err)
	}
	for i := range configs.Items {
		if configs.Items[i].UID == uid {
			return &configs.Items[i], nil
		}
	}
	return nil, fmt.Errorf("%w: configuration %q does not exist", errCannotAct, uid)
}

// canAct returns the check that runs before every write to the Node. It matches
// noderestrictions.Eligible, so the Writer runs it again after every read of the
// Node, including after a conflict.
func (r *SBRRemediationReconciler) canAct(key types.NamespacedName, crUID types.UID) noderestrictions.Eligible {
	return func(ctx context.Context, node *corev1.Node, _ noderestrictions.Record) error {
		current := &medik8sv1alpha1.StorageBasedRemediation{}
		if err := r.apiReader.Get(ctx, key, current); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("%w: request %s no longer exists", errCannotAct, key)
			}
			return fmt.Errorf("get request %s: %w", key, err)
		}
		if current.UID != crUID {
			return fmt.Errorf("%w: request %s was replaced", errCannotAct, key)
		}
		if !current.DeletionTimestamp.IsZero() {
			return fmt.Errorf("%w: request %s is being deleted", errCannotAct, key)
		}
		if !controllerutil.ContainsFinalizer(current, SBRRemediationFinalizer) {
			return fmt.Errorf("%w: request %s has no finalizer", errCannotAct, key)
		}
		if current.Status.NodeUID != node.UID {
			return fmt.Errorf("%w: request %s is bound to Node UID %q, not %q",
				errCannotAct, key, current.Status.NodeUID, node.UID)
		}

		owner, err := blockpernode.DecodeOwner(node.Annotations[blockpernode.OwnerAnnotation])
		if err != nil || owner.Phase != blockpernode.Active || owner.NodeUID != node.UID ||
			owner.ConfigUID != current.Status.ConfigUID {
			return fmt.Errorf("%w: Node %q is not actively assigned to configuration %q",
				errCannotAct, node.Name, current.Status.ConfigUID)
		}
		config, err := r.configByUID(ctx, owner.ConfigUID)
		if err != nil {
			return err
		}
		if config.Spec.GetDetectOnlyMode() {
			return fmt.Errorf("%w: configuration %q is in detect-only mode", errCannotAct, config.Name)
		}

		active, err := r.isActiveRequest(ctx, current)
		if err != nil {
			return err
		}
		if !active {
			return fmt.Errorf("%w: request %s is not the oldest request for Node %q", errCannotAct, key, node.Name)
		}
		return nil
	}
}

// peerCordonAndAccept cordons the target Node and accepts the request, once peerCordonDelay
// has passed since the request was created and no one accepted it yet. It returns
// how long to wait when the delay has not passed.
func (r *SBRRemediationReconciler) peerCordonAndAccept(
	ctx context.Context,
	remediation *medik8sv1alpha1.StorageBasedRemediation,
	config *medik8sv1alpha1.StorageBasedRemediationConfig,
) (time.Duration, error) {
	if meta.IsStatusConditionTrue(remediation.Status.Conditions,
		string(medik8sv1alpha1.SBRRemediationConditionAccepted)) {
		return 0, nil
	}
	due := remediation.CreationTimestamp.Add(config.Spec.GetPeerCordonDelay())
	if wait := time.Until(due); wait > 0 {
		return wait, nil
	}
	return 0, r.cordonAndAccept(ctx, remediation, reasonPeerConfirmedCordon,
		"A peer confirmed the cordon of the target Node")
}

// targetNodeName returns the name of the Node that the request targets: the NHC
// node-name annotation, or the request name when the annotation is absent.
func targetNodeName(remediation *medik8sv1alpha1.StorageBasedRemediation) string {
	if name := remediation.Annotations[annotations.NodeNameAnnotation]; name != "" {
		return name
	}
	return remediation.Name
}

// reconcileBlockPerNode handles a request in BlockPerNode mode. The peer handles
// requests for other Nodes; the target agent handles the request for its own Node.
func (r *SBRRemediationReconciler) reconcileBlockPerNode(
	ctx context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation,
) (ctrl.Result, error) {
	logger := logf.FromContext(ctx).WithValues("request", client.ObjectKeyFromObject(remediation))

	nodeName := targetNodeName(remediation)

	// A deleting request acquires nothing. Releasing its restrictions is SAF-07.
	if !remediation.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil
	}

	node, config, err := r.getActiveAssignedConfig(ctx, nodeName)
	if errors.Is(err, errNoActiveAssignment) {
		logger.Info("Holding the request", "reason", err.Error())
		return ctrl.Result{}, nil
	}
	if err != nil {
		return ctrl.Result{}, err
	}

	if err := r.bindRequest(ctx, remediation, node.UID, config.UID); err != nil {
		if errors.Is(err, errBindingMismatch) {
			logger.Info("Holding the request", "reason", err.Error())
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	active, err := r.isActiveRequest(ctx, remediation)
	if err != nil {
		return ctrl.Result{}, err
	}
	if !active {
		return ctrl.Result{RequeueAfter: pendingRequestRecheck}, nil
	}

	// The active request carries the finalizer before any Node change.
	if !controllerutil.ContainsFinalizer(remediation, SBRRemediationFinalizer) {
		patch := client.MergeFromWithOptions(remediation.DeepCopy(), client.MergeFromWithOptimisticLock{})
		controllerutil.AddFinalizer(remediation, SBRRemediationFinalizer)
		if err := r.Patch(ctx, remediation, patch); err != nil {
			return requeueOnConflict(err)
		}
		return ctrl.Result{Requeue: true}, nil
	}
	// Both paths reach the Node through the Writer, which runs canAct before
	// every write. Only the peer path waits for peerCordonDelay, so only it sets wait.
	var wait time.Duration

	if nodeName == r.ownNodeName {
		err = r.selfCordonAndAccept(ctx, remediation)
	} else {
		wait, err = r.peerCordonAndAccept(ctx, remediation, config)
	}
	// errCannotAct comes from canAct, returned unchanged by the Writer: fresh reads
	// show the request cannot act now. That is a normal outcome, not a failure, so
	// hold the request quietly instead of returning an error with backoff.
	if errors.Is(err, errCannotAct) {
		logger.Info("Holding the request", "reason", err.Error())
		return ctrl.Result{}, nil
	}
	if err != nil {
		return requeueOnConflict(err)
	}
	return ctrl.Result{RequeueAfter: wait}, nil
}

// selfCordonAndAccept cordons the agent's own Node and accepts its active request
// at once. The target does not wait for peerCordonDelay.
func (r *SBRRemediationReconciler) selfCordonAndAccept(
	ctx context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation,
) error {
	return r.cordonAndAccept(ctx, remediation, reasonTargetConfirmedCordon,
		"The target confirmed the cordon of its own Node")
}

// cordonAndAccept cordons the target Node, confirms the cordon on the live Node,
// and sets Accepted=True with the reason. An existing acceptance keeps its reason
// and timestamp. A conflict is retried against fresh data.
func (r *SBRRemediationReconciler) cordonAndAccept(
	ctx context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation, reason, message string,
) error {
	return r.retryOnConflict(ctx, remediation, func() error {
		return r.cordonAndAcceptOnce(ctx, remediation, reason, message)
	})
}

// cordonAndAcceptOnce is one attempt of cordonAndAccept. The cordon goes through
// the Writer, which runs canAct before it writes, so the owner is recorded in the
// same Node update. Acceptance follows only after a live read confirms the Node
// is unschedulable and canAct passes again.
func (r *SBRRemediationReconciler) cordonAndAcceptOnce(
	ctx context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation, reason, message string,
) error {
	accepted := string(medik8sv1alpha1.SBRRemediationConditionAccepted)
	if meta.IsStatusConditionTrue(remediation.Status.Conditions, accepted) {
		return nil
	}

	key := client.ObjectKeyFromObject(remediation)
	check := r.canAct(key, remediation.UID)
	nodeName := targetNodeName(remediation)

	if err := r.nodeWriter.Cordon(ctx, nodeName, remediation.Status.NodeUID, remediation.UID, check); err != nil {
		return fmt.Errorf("cordon Node %q: %w", nodeName, err)
	}

	// Confirm the cordon on the live Node, and check again before writing the status.
	node := &corev1.Node{}
	if err := r.apiReader.Get(ctx, types.NamespacedName{Name: nodeName}, node); err != nil {
		return fmt.Errorf("get Node %q: %w", nodeName, err)
	}
	if !node.Spec.Unschedulable {
		return fmt.Errorf("Node %q is not cordoned", nodeName)
	}
	if err := check(ctx, node, noderestrictions.Record{}); err != nil {
		return err
	}

	patch := client.MergeFromWithOptions(remediation.DeepCopy(), client.MergeFromWithOptimisticLock{})
	meta.SetStatusCondition(&remediation.Status.Conditions, metav1.Condition{
		Type:               accepted,
		Status:             metav1.ConditionTrue,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: remediation.Generation,
	})
	return r.Status().Patch(ctx, remediation, patch)
}

// requeueOnConflict turns a conflict on a write into an immediate, quiet rerun:
// another reconciler wrote first, and the rerun reads fresh data and repeats
// every check. Any other error is returned as it is.
func requeueOnConflict(err error) (ctrl.Result, error) {
	if apierrors.IsConflict(err) {
		return ctrl.Result{Requeue: true}, nil
	}
	return ctrl.Result{}, err
}

// requestWriteAttempts bounds how many times a write to a request runs.
const requestWriteAttempts = 3

// retryOnConflict runs write. After a conflict it reads the request again from
// the API server and runs write again, up to requestWriteAttempts times. Every
// run starts from fresh data, so it repeats all of its checks.
func (r *SBRRemediationReconciler) retryOnConflict(
	ctx context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation, write func() error,
) error {
	key := client.ObjectKeyFromObject(remediation)
	for attempt := 1; ; attempt++ {
		err := write()
		if !apierrors.IsConflict(err) || attempt >= requestWriteAttempts {
			return err
		}
		fresh := &medik8sv1alpha1.StorageBasedRemediation{}
		if err := r.apiReader.Get(ctx, key, fresh); err != nil {
			if apierrors.IsNotFound(err) {
				return fmt.Errorf("%w: request %s no longer exists", errCannotAct, key)
			}
			return fmt.Errorf("read request %s again: %w", key, err)
		}
		if fresh.UID != remediation.UID {
			return fmt.Errorf("%w: request %s was replaced", errCannotAct, key)
		}
		*remediation = *fresh
	}
}
