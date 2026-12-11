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
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	medik8sv1alpha1 "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

// The cleanup scan observes the live workloads and attachments of one target
// inside the saved observation window. It is read-only: removal and detach
// belong to their own controllers. One reconciliation runs at most one scan,
// and every scan operation shares one context bounded by the remaining
// observation time. No individual check has its own duration limit.

// cleanupScanPageSize is the fixed page size of the scan's paginated lists.
const cleanupScanPageSize = 500

// cleanupFindings holds what one scan observed. Counts cover every relevant
// object, whatever its phase, finalizers, or deletion timestamp: a
// terminating object still counts as present. Completeness is recorded per
// check, so an unknown count never becomes zero and established counts from
// finished pages survive a failure elsewhere.
type cleanupFindings struct {
	// pods are the relevant Pods by UID.
	pods map[types.UID]*corev1.Pod
	// attachments are the relevant VolumeAttachments by UID.
	attachments map[types.UID]*storagev1.VolumeAttachment
	// incomplete flags, one per check category.
	incompletePods        bool
	incompleteAttachments bool
	incompleteNode        bool
	incompleteExclusions  bool
}

func newCleanupFindings() *cleanupFindings {
	return &cleanupFindings{
		pods:        map[types.UID]*corev1.Pod{},
		attachments: map[types.UID]*storagev1.VolumeAttachment{},
	}
}

// completeAndEmpty reports whether every check completed and observed no
// relevant Pod and no relevant VolumeAttachment. Only this state permits an
// early completion.
func (f *cleanupFindings) completeAndEmpty() bool {
	return !f.incompletePods && !f.incompleteAttachments && !f.incompleteNode && !f.incompleteExclusions &&
		len(f.pods) == 0 && len(f.attachments) == 0
}

// cleanupScanOutcome is the result of one scan.
type cleanupScanOutcome struct {
	findings *cleanupFindings
	// deleting reports that the live request has started deletion: the
	// caller stops new cleanup actions and releases.
	deleting bool
	// completed reports that the live gate found a recorded terminal
	// result before any workload read ran: the caller routes the request to
	// restriction maintenance, which runs no scan.
	completed bool
	// held carries the errCannotAct reason that live state produced during
	// the scan: the state can change back, so the caller requeues quietly.
	held error
}

// runCleanupScan runs one bounded scan. The scan registers itself before its
// final pre-scan live checks, so an event that arrived earlier cannot let a
// scan run against state the live read already replaced. Those pre-scan
// checks repeat the complete live gate and run under the shared scan
// context, so the observation deadline and a registry cancellation can end
// them. The parent context still covers the caller's final checks and the
// release, which run after any cancellation.
func (r *SBRRemediationReconciler) runCleanupScan(
	ctx context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation,
	_ *corev1.Node, deadline time.Time,
) (cleanupScanOutcome, error) {
	logger := logf.FromContext(ctx).WithValues("request", client.ObjectKeyFromObject(remediation))
	remaining := time.Until(deadline)
	if remaining <= 0 {
		// The window is over: the caller handles the deadline result without
		// reading workloads.
		return cleanupScanOutcome{findings: newCleanupFindings()}, nil
	}
	scanCtx, cancel := context.WithTimeout(ctx, remaining)
	defer cancel()
	r.cleanupScans.register(remediation.UID, client.ObjectKeyFromObject(remediation),
		remediation.Status.ConfigUID, targetNodeName(remediation), remediation.Status.NodeUID,
		cancel)
	defer r.cleanupScans.unregister(remediation.UID)

	findings := newCleanupFindings()

	// Final pre-scan live checks, after the registration closed the race for
	// earlier events. The complete gate repeats: the expected request
	// identity, no deletion, the finalizer, the saved bindings, the matching
	// acceptance, the bound configuration that still permits this policy,
	// and the one active request. Every check runs under the shared scan
	// context, so neither the deadline nor a cancellation can leave it stuck.
	gatePassed := false
	liveState, err := r.cleanupLiveState(scanCtx, r.oosFacts(remediation))
	switch {
	case err != nil && scanCtx.Err() != nil:
		// The window ended or a watch event cancelled the scan before the
		// gate completed. No workload read ran: the Node identity check
		// stays incomplete so the findings can never appear complete and
		// empty.
		findings.incompleteNode = true
	case err != nil && errors.Is(err, errCannotAct):
		// A live check rejected the request. Only a started deletion
		// preempts the plan's release path; any other hold requeues. The
		// follow-up read runs under its own short deadline, so a stalled
		// API cannot hold the reconcile worker after the cancellation.
		fresh, readErr := r.followUpLiveRequest(ctx, remediation)
		if readErr == nil && !fresh.DeletionTimestamp.IsZero() {
			return cleanupScanOutcome{findings: findings, deleting: true}, nil
		}
		if readErr != nil {
			return cleanupScanOutcome{}, readErr
		}
		logger.Info("The scan holds the request", "reason", err.Error())
		return cleanupScanOutcome{findings: findings, held: err}, nil
	case err != nil:
		return cleanupScanOutcome{}, err
	case cleanupTerminalRecorded(liveState):
		// The gate permits completed requests because restriction
		// maintenance shares it. A completed request starts no workload
		// read: the caller must route it to maintenance.
		logger.Info("The scan stops: the request already records a terminal result")
		return cleanupScanOutcome{findings: findings, completed: true}, nil
	default:
		gatePassed = true
	}

	if gatePassed {
		// Node identity: the live target Node still has the saved UID.
		if node, err := r.liveNode(scanCtx, targetNodeName(remediation)); err != nil ||
			node.UID != remediation.Status.NodeUID {
			reason := "the live Node read failed"
			if err == nil {
				reason = fmt.Sprintf("the live Node UID %q is not the saved UID %q",
					node.UID, remediation.Status.NodeUID)
			}
			logger.Info("The scan cannot confirm the Node identity", "reason", reason)
			findings.incompleteNode = true
		}

		// Pods and VolumeAttachments are read independently: one failing or
		// slow check never suppresses the other, and both join the scan
		// before it leaves.
		var pods group[cleanupPage[corev1.Pod]]
		var attachments group[cleanupPage[storagev1.VolumeAttachment]]
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			pods.set(r.listScanPods(scanCtx, targetNodeName(remediation)))
		}()
		go func() {
			defer wg.Done()
			attachments.set(r.listScanVolumeAttachments(scanCtx, targetNodeName(remediation)))
		}()
		wg.Wait()

		for _, pod := range pods.value.items {
			if findings.pods[pod.UID] == nil {
				copied := pod
				findings.pods[pod.UID] = &copied
			}
		}
		if !pods.value.complete {
			findings.incompletePods = true
		}
		for _, attachment := range attachments.value.items {
			if findings.attachments[attachment.UID] == nil {
				copied := attachment
				findings.attachments[attachment.UID] = &copied
			}
		}
		if !attachments.value.complete {
			findings.incompleteAttachments = true
		}

		// Exclusion lookups need the bound configuration, resolved live
		// through the saved UID. A configuration failure leaves the scan
		// incomplete and every object counted.
		config, configErr := r.configByUID(scanCtx, remediation.Status.ConfigUID)
		if configErr != nil {
			logger.Info("The scan cannot resolve the bound configuration", "reason", configErr.Error())
			findings.incompleteExclusions = true
		} else {
			r.applyScanExclusions(scanCtx, config, targetNodeName(remediation), findings)
		}
	}

	// A cancelled or expired scan reads the live request again under its own
	// short deadline: an observed deletion preempts every later step. Any
	// other outcome of a cancelled scan is incomplete - including reads that
	// had finished before the cancellation - so observations from a scan the
	// window or the policy ended mid-flight never count as complete early
	// evidence. The pre-scan gate applies the same rule.
	if scanCtx.Err() != nil {
		fresh, err := r.followUpLiveRequest(ctx, remediation)
		switch {
		case err != nil:
			return cleanupScanOutcome{}, err
		case !fresh.DeletionTimestamp.IsZero():
			return cleanupScanOutcome{findings: findings, deleting: true}, nil
		default:
			findings.incompleteNode = true
		}
	}
	return cleanupScanOutcome{findings: findings}, nil
}

// followUpLiveRequest reads the live request with its own short deadline, so
// a stalled API response cannot hold the reconcile worker after the scan's
// shared context ended.
func (r *SBRRemediationReconciler) followUpLiveRequest(
	ctx context.Context, expected *medik8sv1alpha1.StorageBasedRemediation,
) (*medik8sv1alpha1.StorageBasedRemediation, error) {
	readCtx, cancel := context.WithTimeout(ctx, cleanupFollowUpReadTimeout)
	defer cancel()
	return r.liveCleanupRequest(readCtx, expected)
}

// group carries one goroutine's result to the coordinating scan.
type group[T any] struct {
	once   sync.Once
	value  T
	filled bool
}

func (g *group[T]) set(value T) {
	g.once.Do(func() {
		g.value = value
		g.filled = true
	})
}

// cleanupPage is one paginated list's result: the objects of every page the
// scan could complete, and whether the list ended complete.
type cleanupPage[T any] struct {
	items    []T
	complete bool
}

// listScanPods lists the Pods of the Node across all namespaces with the
// supported spec.nodeName field selector, page by page, and also checks each
// returned Pod's assigned Node name.
func (r *SBRRemediationReconciler) listScanPods(
	scanCtx context.Context, nodeName string,
) cleanupPage[corev1.Pod] {
	page := cleanupPage[corev1.Pod]{}
	seenTokens := map[string]bool{}
	token := ""
	for {
		var list corev1.PodList
		err := r.apiReader.List(scanCtx, &list,
			client.MatchingFields{"spec.nodeName": nodeName},
			client.Limit(cleanupScanPageSize), client.Continue(token))
		if err != nil {
			// A failed page, an expired token, or a cancelled read leaves the
			// list incomplete; the finished pages keep their findings.
			return page
		}
		for i := range list.Items {
			if list.Items[i].Spec.NodeName == nodeName {
				page.items = append(page.items, list.Items[i])
			}
		}
		token = list.Continue
		if token == "" {
			page.complete = true
			return page
		}
		if seenTokens[token] {
			// A repeated token never moves the list forward: the read is
			// abandoned as incomplete rather than looping.
			return page
		}
		seenTokens[token] = true
	}
}

// listScanVolumeAttachments lists the VolumeAttachments at cluster scope and
// filters them by the Node. There is no supported field selector for the
// Node of a VolumeAttachment, so absence is never derived from Pod results.
func (r *SBRRemediationReconciler) listScanVolumeAttachments(
	scanCtx context.Context, nodeName string,
) cleanupPage[storagev1.VolumeAttachment] {
	page := cleanupPage[storagev1.VolumeAttachment]{}
	seenTokens := map[string]bool{}
	token := ""
	for {
		var list storagev1.VolumeAttachmentList
		if err := r.apiReader.List(scanCtx, &list,
			client.Limit(cleanupScanPageSize), client.Continue(token)); err != nil {
			return page
		}
		for i := range list.Items {
			if list.Items[i].Spec.NodeName == nodeName {
				page.items = append(page.items, list.Items[i])
			}
		}
		token = list.Continue
		if token == "" {
			page.complete = true
			return page
		}
		if seenTokens[token] {
			return page
		}
		seenTokens[token] = true
	}
}

// applyScanExclusions removes only the objects whose SBR identity the scan
// could fully establish: the managed agent Pods of the bound configuration
// and the VolumeAttachments their storage probes use. Labels identify
// candidates; UIDs and ownership links authorize exclusions. Anything less
// leaves the object counted, and an API failure marks the scan incomplete.
func (r *SBRRemediationReconciler) applyScanExclusions(
	scanCtx context.Context,
	config *medik8sv1alpha1.StorageBasedRemediationConfig,
	nodeName string, findings *cleanupFindings,
) {
	logger := logf.FromContext(scanCtx)
	if len(findings.pods) == 0 {
		return
	}

	// The managed DaemonSet of the bound configuration. Discovering probe
	// readiness is not a cleanup concern: terminating resources count here,
	// so only the managed identity is checked.
	daemon := &appsv1.DaemonSet{}
	if err := r.apiReader.Get(scanCtx, types.NamespacedName{
		Name: "sbr-agent-" + config.Name, Namespace: config.Namespace,
	}, daemon); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Info("The scan cannot read the managed DaemonSet", "reason", err.Error())
			findings.incompleteExclusions = true
		}
		return
	}
	if daemon.UID == "" || !managedProbeDaemonSet(config, daemon) {
		// Not the managed agent DaemonSet of this configuration: nothing is
		// excluded on labels or names alone.
		return
	}
	// The controlling owner of the DaemonSet must be the configuration
	// itself. The managed-probe check above compares the owner UID, but a
	// reference of another kind with the same UID also matches a UID check,
	// so the kind is checked here explicitly.
	if controller := metav1.GetControllerOf(daemon); controller == nil ||
		controller.Kind != "StorageBasedRemediationConfig" {
		return
	}

	candidates := make([]*corev1.Pod, 0, len(findings.pods))
	for _, pod := range findings.pods {
		if pod.Namespace != config.Namespace || pod.Spec.NodeName != nodeName {
			continue
		}
		controller := metav1.GetControllerOf(pod)
		if controller == nil || controller.Kind != "DaemonSet" || controller.UID != daemon.UID {
			continue
		}
		if pod.Labels[blockpernode.ConfigurationUIDLabel] == string(config.UID) {
			candidates = append(candidates, pod)
		}
	}
	slices.SortFunc(candidates, func(a, b *corev1.Pod) int {
		return strings.Compare(string(a.UID), string(b.UID))
	})

	for _, listed := range candidates {
		if r.excludeAgentProbe(scanCtx, config, nodeName, daemon, listed, findings) {
			delete(findings.pods, listed.UID)
		}
	}
}

// excludeAgentProbe checks the complete identity chain of one agent Pod and
// its storage probe: the live Pod, its ephemeral probe claim, the claim's
// volume, and the attachment that uses the volume on the target Node. It
// reports whether the Pod was proven to be the managed agent of the bound
// configuration, and it removes the linked attachment only when every link
// matched. An unproven chain leaves everything counted; an API failure marks
// the scan incomplete.
func (r *SBRRemediationReconciler) excludeAgentProbe(
	scanCtx context.Context,
	config *medik8sv1alpha1.StorageBasedRemediationConfig,
	nodeName string, daemon *appsv1.DaemonSet, listed *corev1.Pod,
	findings *cleanupFindings,
) bool {
	logger := logf.FromContext(scanCtx).WithValues("pod", client.ObjectKeyFromObject(listed))

	// The live Pod must be the same object the scan listed.
	pod := &corev1.Pod{}
	err := r.apiReader.Get(scanCtx, client.ObjectKeyFromObject(listed), pod)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Info("The scan cannot read the agent Pod live", "reason", err.Error())
			findings.incompleteExclusions = true
		}
		return false
	}
	if pod.UID == "" || pod.UID != listed.UID || pod.Spec.NodeName != nodeName {
		return false
	}
	// The live Pod answers to the same DaemonSet and the bound
	// configuration. A Pod whose controller reference or configuration label
	// no longer matches keeps its place in the findings.
	liveController := metav1.GetControllerOf(pod)
	if liveController == nil || liveController.Kind != "DaemonSet" ||
		liveController.UID != daemon.UID {
		return false
	}
	if pod.Labels[blockpernode.ConfigurationUIDLabel] != string(config.UID) {
		return false
	}

	// The ephemeral storage probe of the agent: the claim it produces.
	volumeFound := false
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == blockpernode.ProbeVolume && volume.Ephemeral != nil {
			volumeFound = true
		}
	}
	if !volumeFound {
		return false
	}
	claimName := pod.Name + "-" + blockpernode.ProbeVolume

	claim := &corev1.PersistentVolumeClaim{}
	err = r.apiReader.Get(scanCtx, types.NamespacedName{
		Namespace: pod.Namespace, Name: claimName,
	}, claim)
	if err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Info("The scan cannot read the probe claim", "reason", err.Error())
			findings.incompleteExclusions = true
		}
		return false
	}
	if claim.UID == "" {
		return false
	}
	if controller := metav1.GetControllerOf(claim); controller == nil ||
		controller.Kind != "Pod" || controller.UID != pod.UID {
		return false
	}
	if claim.Spec.VolumeName == "" {
		return false
	}

	volume := &corev1.PersistentVolume{}
	if err := r.apiReader.Get(scanCtx, types.NamespacedName{Name: claim.Spec.VolumeName}, volume); err != nil {
		if !apierrors.IsNotFound(err) {
			logger.Info("The scan cannot read the probe volume", "reason", err.Error())
			findings.incompleteExclusions = true
		}
		return false
	}
	if volume.UID == "" || volume.Spec.CSI == nil || volume.Spec.CSI.Driver == "" {
		return false
	}
	if ref := volume.Spec.ClaimRef; ref == nil ||
		ref.Name != claim.Name || ref.Namespace != claim.Namespace || ref.UID != claim.UID {
		return false
	}

	// The attachment that uses the probe volume on the target Node, from the
	// attachments the scan established.
	excludedAttachment := false
	for uid, attachment := range findings.attachments {
		if attachment.Spec.NodeName != nodeName ||
			attachment.Spec.Source.PersistentVolumeName == nil ||
			*attachment.Spec.Source.PersistentVolumeName != volume.Name ||
			attachment.Spec.Attacher != volume.Spec.CSI.Driver {
			continue
		}
		delete(findings.attachments, uid)
		excludedAttachment = true
	}
	// The Pod is proven; the linked attachment is gone when one matched.
	_ = excludedAttachment
	return true
}
