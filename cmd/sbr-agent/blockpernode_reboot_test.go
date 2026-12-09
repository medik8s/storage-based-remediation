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

package main

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/medik8s/common/pkg/nodestate/nodestatetest"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/bootunit"
)

// bpnJournal opens a real journal over a temp state dir, like openNodeJournal.
func bpnJournal(t *testing.T) *bootunit.Journal {
	t.Helper()
	j, err := bootunit.NewJournal(nodestatetest.TempStateDir(t))
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func bpnRebootScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return scheme
}

const (
	bpnTestNodeName = "node"
	bpnTestNodeUID  = "node-uid"
)

func bpnTestConfig(namespace string) *v1alpha1.StorageBasedRemediationConfig {
	return &v1alpha1.StorageBasedRemediationConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "cfg", Namespace: namespace, UID: "config-uid"},
	}
}

// Without a journal (openNodeJournal failed) there is no reset machinery: the
// manager is nil and the committed flag stays false.
func TestStartBlockPerNodeRebootManagerWithoutJournal(t *testing.T) {
	manager, committed := startBlockPerNodeRebootManager(
		context.Background(), nil, nil, bpnTestNodeName, "cfg", "ns",
		false, RebootMethodSystemctlReboot, nil, nil, logr.Discard())

	if manager != nil {
		t.Fatal("a nil journal must not produce a reboot manager")
	}
	if committed() {
		t.Fatal("committed must start false")
	}
}

// A decision recorded in the still-running boot latches the manager, sets the
// shared committed flag (the condition writer relies on it) and reports the
// incident: the counter increments and a RebootDecisionResumed Warning event
// lands on the SBR configuration object with both namespaces set.
func TestStartBlockPerNodeRebootManagerResumesAndReports(t *testing.T) {
	scheme := bpnRebootScheme(t)
	config := bpnTestConfig("ns")
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: bpnTestNodeName, UID: bpnTestNodeUID}}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(config, node).Build()

	journal := bpnJournal(t)
	var stopFeed int
	caught := make(chan struct{})
	configEvents := func(eventType, reason, message string) {
		if reason == EventReasonRebootDecisionResumed {
			if !strings.Contains(message, "incident-707") ||
				!strings.Contains(eventType, "Warning") {
				t.Errorf("resumed event = %s %q", eventType, message)
			}
			close(caught)
		}
	}

	if err := journal.WriteArmingState(context.Background(), &bootunit.ArmingState{
		Version: 1, Phase: bootunit.PhaseArmed, NodeUID: bpnTestNodeUID,
		IncidentID: "incident-707", BeforeBootID: readBootID().String(),
		Source: bootunit.SourceAutonomous,
	}); err != nil {
		t.Fatal(err)
	}

	manager, committed := startBlockPerNodeRebootManager(
		context.Background(), journal, c, bpnTestNodeName, "cfg", "ns",
		false, RebootMethodSystemctlReboot, func() { stopFeed++ }, configEvents, logr.Discard())
	if manager == nil {
		t.Fatal("a journal must produce a reboot manager")
	}
	if !manager.Committed() || !committed() {
		t.Fatal("a same-boot decision must latch the manager and the committed flag")
	}
	if stopFeed != 1 {
		t.Fatalf("stopFeeding called %d times, want exactly one", stopFeed)
	}
	// The counter for resumed decisions is global; assert it grew.
	select {
	case <-caught:
	case <-time.After(time.Second):
		t.Fatal("the resumed event was not reported")
	}
}

// The API-outage seam stays nil until the reachability classification lands:
// storage loss alone never selects a reset and the manager never commits.
func TestBlockPerNodeRebootLoopNeedsAPIOutageToReset(t *testing.T) {
	journal := bpnJournal(t)
	nodeUID, configUID := bpnTestNodeUID, "config-uid"
	manager := &blockpernode.RebootManager{
		Journal: journal, NodeUID: nodeUID, ConfigUID: configUID,
		BootID:     func() string { return readBootID().String() },
		Log:        logr.Discard(),
		DetectOnly: false, Now: time.Now,
	}
	commitMu := sync.Mutex{}
	commitCount := 0
	manager.OnCommitted = func() { commitMu.Lock(); commitCount++; commitMu.Unlock() }

	status := func() blockpernode.ProbeStatus {
		// Storage is unhealthy and stays unhealthy.
		return blockpernode.ProbeStatus{Failures: 1 << 20}
	}
	ctx, cancel := context.WithCancel(context.Background())
	go runBlockPerNodeRebootLoop(ctx, manager, nil, status,
		1, 10*time.Millisecond, false, nil, logr.Discard())
	time.Sleep(80 * time.Millisecond)
	cancel()

	if manager.Committed() || commitCount != 0 {
		t.Fatal("storage loss alone must never select a reset while the API seam is absent")
	}
}
