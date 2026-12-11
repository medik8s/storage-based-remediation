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
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	medik8sv1alpha1 "github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
)

// Optional reporting for the cleanup phase. Events are best effort: a failed
// or missing Event never blocks the terminal status update or the release.
// A bounded queue and one background worker keep reporting outside
// reconciliation, and one reserved findings hash suppresses duplicate
// reports across peers and restarts.

const (
	// cleanupFindingsHashAnnotation stores the findings hash of the last
	// report that was reserved for this CR. It is an implementation detail,
	// not a CRD field.
	cleanupFindingsHashAnnotation = "sbr.medik8s.io/cleanup-findings-hash"

	// cleanupReportQueueSize bounds the pending reports. A full queue drops
	// a report instead of blocking reconciliation.
	cleanupReportQueueSize = 16

	// ReasonWorkloadsRemain reports established remaining Pods or
	// VolumeAttachments.
	ReasonWorkloadsRemain = "WorkloadsRemain"

	// ReasonWorkloadObservationIncomplete reports checks that could not
	// complete. An unknown count never appears as zero confirmed objects.
	ReasonWorkloadObservationIncomplete = "WorkloadObservationIncomplete"

	// ReasonOutOfServiceTaintConflict reports the exact-taint value
	// conflict on the target Node.
	ReasonOutOfServiceTaintConflict = "OutOfServiceTaintConflict"

	// cleanupReportOperationTimeout bounds one background metadata
	// operation. It is not a scan timeout.
	cleanupReportOperationTimeout = 10 * time.Second
)

// cleanupReportEvent is one Event to deliver after a report reservation.
type cleanupReportEvent struct {
	eventType string
	reason    string
	message   string
}

// cleanupReport is one submitted report: the CR it describes, the findings
// hash that identifies it, and the Events to emit after the reservation.
type cleanupReport struct {
	key             types.NamespacedName
	crUID           types.UID
	resourceVersion string
	hash            string
	events          []cleanupReportEvent
}

// cleanupReporter owns the report queue and the worker. It runs for the
// manager's lifetime; a nil recorder or a nil reporter disables reporting.
type cleanupReporter struct {
	// reader reads the live CR before reserving a report.
	reader client.Reader
	// writer sends the conditional metadata patch that reserves a report.
	writer client.Client
	// recorder returns the Event recorder to use, or nil to disable
	// delivery. It is read lazily so wiring can set it after construction.
	recorder func() record.EventRecorder
	queue    chan cleanupReport
}

func newCleanupReporter(
	reader client.Reader, writer client.Client, recorder func() record.EventRecorder,
) *cleanupReporter {
	return &cleanupReporter{
		reader:   reader,
		writer:   writer,
		recorder: recorder,
		queue:    make(chan cleanupReport, cleanupReportQueueSize),
	}
}

// Start runs the reporting worker until the manager's context ends. It
// implements manager.Runnable.
func (r *cleanupReporter) Start(ctx context.Context) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case report := <-r.queue:
			r.deliver(ctx, report)
		}
	}
}

// submit offers a report to the worker without blocking reconciliation: a
// full queue discards it, and no result of the policy depends on it.
func (r *cleanupReporter) submit(report cleanupReport) {
	if r == nil || len(report.events) == 0 {
		return
	}
	select {
	case r.queue <- report:
	default:
	}
}

// deliver reserves the report hash on the live CR with one conditional
// metadata patch, and only the writer that confirms a new reservation emits
// its Events. A stale, unchanged, failed, or uncertain reservation drops the
// report silently: delivery is optional.
func (r *cleanupReporter) deliver(ctx context.Context, report cleanupReport) {
	logger := logf.FromContext(ctx).WithValues("request", report.key)
	reportCtx, cancel := context.WithTimeout(ctx, cleanupReportOperationTimeout)
	defer cancel()

	live := &medik8sv1alpha1.StorageBasedRemediation{}
	if err := r.reader.Get(reportCtx, report.key, live); err != nil {
		logger.V(1).Info("The report was dropped: the live request cannot be read", "reason", err.Error())
		return
	}
	if live.UID != report.crUID || !live.DeletionTimestamp.IsZero() ||
		live.ResourceVersion != report.resourceVersion {
		// A stale report describes an object version the cluster replaced.
		return
	}
	if live.Annotations != nil && live.Annotations[cleanupFindingsHashAnnotation] == report.hash {
		// Another worker already reserved these findings.
		return
	}

	patch := client.MergeFromWithOptions(live.DeepCopy(), client.MergeFromWithOptimisticLock{})
	if live.Annotations == nil {
		live.Annotations = map[string]string{}
	}
	live.Annotations[cleanupFindingsHashAnnotation] = report.hash
	if err := r.writer.Patch(reportCtx, live, patch); err != nil {
		// A failed or uncertain reservation drops the report: another
		// worker may have won it, and delivery is optional.
		logger.V(1).Info("The report was dropped: the reservation did not confirm", "reason", err.Error())
		return
	}

	recorder := r.recorder()
	if recorder == nil {
		return
	}
	for _, event := range report.events {
		recorder.Event(live, event.eventType, event.reason, event.message)
	}
}

// submitCleanupFindings offers one findings report. It never blocks the
// reconcile and has no effect on the policy result.
func (r *SBRRemediationReconciler) submitCleanupFindings(
	_ context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation, findings *cleanupFindings,
) {
	if r.cleanupReports == nil || r.Recorder == nil {
		return
	}
	report := findings.report(remediation)
	if len(report.events) == 0 {
		return
	}
	r.cleanupReports.submit(report)
}

// submitTaintConflictReport offers the exact-taint value conflict report.
// The best-effort rules match the findings reports.
func (r *SBRRemediationReconciler) submitTaintConflictReport(
	_ context.Context, remediation *medik8sv1alpha1.StorageBasedRemediation, nodeName string,
) {
	if r.cleanupReports == nil || r.Recorder == nil {
		return
	}
	r.cleanupReports.submit(cleanupReport{
		key:             client.ObjectKeyFromObject(remediation),
		crUID:           remediation.UID,
		resourceVersion: remediation.ResourceVersion,
		// The hash names the phase the conflict was observed in, so a
		// conflict that returns in another phase is reported again instead
		// of being suppressed by the reservation of an earlier phase.
		hash: hashCleanupFindings("conflict", cleanupConflictPhase(remediation),
			string(remediation.UID), nodeName),
		events: []cleanupReportEvent{{
			eventType: "Warning",
			reason:    ReasonOutOfServiceTaintConflict,
			message:   cleanupConflictMessage(remediation, nodeName),
		}},
	})
}

// cleanupConflictPhase names the cleanup phase a conflict report describes.
func cleanupConflictPhase(remediation *medik8sv1alpha1.StorageBasedRemediation) string {
	switch {
	case cleanupTerminalRecorded(remediation):
		return "completed"
	case remediation.Status.OOSConfirmedAt != nil:
		return "observing"
	default:
		return "unconfirmed"
	}
}

// cleanupConflictMessage states the exact-taint value conflict. The sentence
// it selects from the saved state never presents a finished observation as
// a running one.
func cleanupConflictMessage(remediation *medik8sv1alpha1.StorageBasedRemediation, nodeName string) string {
	window := "No cleanup observation window has started."
	switch cleanupConflictPhase(remediation) {
	case "observing":
		window = "The saved observation window continues unchanged."
	case "completed":
		window = "The cleanup already completed; SBR preserves the saved confirmation time."
	}
	return fmt.Sprintf(
		"Node %s carries a taint with the OutOfService key and effect but another value. "+
			"SBR keeps the entry and waits. %s", nodeName, window)
}

// report builds the optional Events and the findings hash of one scan.
// The hash covers the resource kinds, the observed UIDs, the established
// counts, and the incomplete-check categories; timestamps, iteration
// numbers, and variable API error text are excluded.
func (f *cleanupFindings) report(remediation *medik8sv1alpha1.StorageBasedRemediation) cleanupReport {
	report := cleanupReport{
		key:             client.ObjectKeyFromObject(remediation),
		crUID:           remediation.UID,
		resourceVersion: remediation.ResourceVersion,
	}
	nodeName := targetNodeName(remediation)

	podUIDs := make([]string, 0, len(f.pods))
	for uid := range f.pods {
		podUIDs = append(podUIDs, string(uid))
	}
	attachmentUIDs := make([]string, 0, len(f.attachments))
	for uid := range f.attachments {
		attachmentUIDs = append(attachmentUIDs, string(uid))
	}
	slices.Sort(podUIDs)
	slices.Sort(attachmentUIDs)

	var events []cleanupReportEvent
	if established := len(f.pods) + len(f.attachments); established > 0 {
		var parts []string
		if count := len(f.pods); count > 0 {
			parts = append(parts, cleanupCountWording(f, "Pod", count))
		}
		if count := len(f.attachments); count > 0 {
			parts = append(parts, cleanupCountWording(f, "VolumeAttachment", count))
		}
		events = append(events, cleanupReportEvent{
			eventType: "Normal",
			reason:    ReasonWorkloadsRemain,
			message: fmt.Sprintf("The OutOfService observation still found %s on Node %s. "+
				"SBR does not delete workloads or volume attachments.", strings.Join(parts, " and "), nodeName),
		})
	}
	if f.incompletePods || f.incompleteAttachments || f.incompleteNode || f.incompleteExclusions {
		var categories []string
		if f.incompletePods {
			categories = append(categories, "the Pod count is unknown")
		}
		if f.incompleteAttachments {
			categories = append(categories, "the VolumeAttachment count is unknown")
		}
		if f.incompleteNode {
			categories = append(categories, "the live Node identity is unknown")
		}
		if f.incompleteExclusions {
			categories = append(categories, "the agent and probe identities are unknown")
		}
		events = append(events, cleanupReportEvent{
			eventType: "Warning",
			reason:    ReasonWorkloadObservationIncomplete,
			message: fmt.Sprintf("The OutOfService observation window could not complete its checks: %s. "+
				"Unknown checks never count as zero confirmed objects.", strings.Join(categories, ". ")),
		})
	}

	report.events = events
	report.hash = hashCleanupFindings(
		"findings", podsKey(podUIDs), attachmentsKey(attachmentUIDs),
		fmt.Sprintf("%t", f.incompletePods), fmt.Sprintf("%t", f.incompleteAttachments),
		fmt.Sprintf("%t", f.incompleteNode), fmt.Sprintf("%t", f.incompleteExclusions))
	return report
}

func podsKey(uids []string) string {
	return "pods:" + strings.Join(uids, ",")
}

// cleanupCountWording states one observed count. An unfinished list makes
// the count a lower bound, and an identity check that could not complete
// makes it a candidate count: the recorded objects may still be the managed
// agent or its probe, so they are never presented as established workloads.
func cleanupCountWording(f *cleanupFindings, kind string, count int) string {
	switch {
	case f.incompleteExclusions:
		return fmt.Sprintf("up to %d %s(s), which may include the managed agent or probe", count, kind)
	case kind == "Pod" && f.incompletePods, kind == "VolumeAttachment" && f.incompleteAttachments:
		return fmt.Sprintf("at least %d %s(s)", count, kind)
	default:
		return fmt.Sprintf("%d %s(s)", count, kind)
	}
}

func attachmentsKey(uids []string) string {
	return "attachments:" + strings.Join(uids, ",")
}

// hashCleanupFindings builds the stable identity of one report.
func hashCleanupFindings(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "|")))
	return hex.EncodeToString(sum[:])
}

// cleanupRecorderOf returns the reconciler's Event recorder, or nil.
func (r *SBRRemediationReconciler) cleanupRecorderOf() record.EventRecorder {
	return r.Recorder
}
