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
	"errors"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/tools/record"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockdevice"
	"github.com/medik8s/storage-based-remediation/v5/internal/blockformat"
	"github.com/medik8s/storage-based-remediation/v5/internal/mocks"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

// outageOpener fails to open the device while the storage is down.
type outageOpener struct{ down *atomic.Bool }

func (o outageOpener) Open(path string) (*os.File, error) {
	if o.down.Load() {
		return nil, errors.New("storage is down")
	}
	return sbrAgentTestOpener{}.Open(path)
}

// An agent that loses its storage must not report healthy peers because of its own failed
// reads, neither during the outage nor when the storage returns. After the outage it must
// report peers again without a restart. The clock is simulated.
func TestStorageOutage_PeerReports(t *testing.T) {
	const (
		heartbeatInterval = 15 * time.Second
		clusterName       = "outage-test"
	)

	for _, tc := range []struct {
		name     string
		allHosts bool // the peers lose the storage too, and get it back later than this agent
	}{
		{name: "one host loses storage"},
		{name: "all hosts lose storage", allHosts: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			initTestLogger(t)
			path := createBlockModeDevice(t)

			var down atomic.Bool
			oldOpener, oldStaleAge := blockdevice.DeviceOpener, sbrUnhealthyConditionStaleAge
			blockdevice.DeviceOpener = outageOpener{&down}
			sbrUnhealthyConditionStaleAge = 24 * time.Hour // no change from True to Unknown in this test
			defer func() { blockdevice.DeviceOpener, sbrUnhealthyConditionStaleAge = oldOpener, oldStaleAge }()

			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())

				// Record every status that the agent writes, so that a short-lived one counts too.
				var mu sync.Mutex
				reports := map[string][]corev1.ConditionStatus{}
				scheme := runtime.NewScheme()
				if err := errors.Join(corev1.AddToScheme(scheme), v1alpha1.AddToScheme(scheme)); err != nil {
					t.Fatal(err)
				}
				k8sClient := fake.NewClientBuilder().WithScheme(scheme).
					WithStatusSubresource(&corev1.Node{}).
					WithInterceptorFuncs(interceptor.Funcs{SubResourceUpdate: func(
						ctx context.Context, c client.Client, sub string, obj client.Object, opts ...client.SubResourceUpdateOption,
					) error {
						for _, cond := range obj.(*corev1.Node).Status.Conditions {
							if cond.Type == v1alpha1.NodeConditionSBRStorageUnhealthy {
								mu.Lock()
								reports[obj.GetName()] = append(reports[obj.GetName()], cond.Status)
								mu.Unlock()
							}
						}
						return c.SubResource(sub).Update(ctx, obj, opts...)
					}}).Build()
				expectReports := func(when, node string, want ...corev1.ConditionStatus) {
					t.Helper()
					mu.Lock()
					defer mu.Unlock()
					if !slices.Equal(reports[node], want) {
						t.Errorf("%s: reports for %s = %v, want %v", when, node, reports[node], want)
					}
				}

				reportUnhealthy := func(name string) {
					t.Helper()
					node := &corev1.Node{}
					if err := k8sClient.Get(ctx, client.ObjectKey{Name: name}, node); err != nil {
						t.Fatal(err)
					}
					node.Status.Conditions = append(node.Status.Conditions, corev1.NodeCondition{
						Type: v1alpha1.NodeConditionSBRStorageUnhealthy, Status: corev1.ConditionTrue,
						LastTransitionTime: metav1.Now()})
					if err := k8sClient.Status().Update(ctx, node); err != nil {
						t.Fatal(err)
					}
				}

				// The peers write through their own handle, which the outage of this host does not affect.
				peerDevice, err := blockdevice.OpenWithTimeout(path, 2*time.Second, logr.Discard())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = peerDevice.Close() }()

				var peersDown atomic.Bool
				stopped := map[string]*atomic.Bool{}
				startPeer := func(name string) {
					t.Helper()
					stop := &atomic.Bool{}
					stopped[name] = stop
					if err := k8sClient.Create(ctx, &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}}); err != nil {
						t.Fatal(err)
					}
					nm, err := sbdprotocol.NewNodeManager(blockformat.NewBlockDeviceAdapter(
						blockformat.NewOffsetDevice(peerDevice, blockformat.BlockHeartbeatRegionOffset, 0),
						blockformat.NewSharedCloser(peerDevice)), sbdprotocol.NodeManagerConfig{
						ClusterName:  clusterName,
						Logger:       logr.Discard(),
						NodeMapStore: blockformat.NewBlockNodeMapStore(peerDevice, logr.Discard()),
					})
					if err != nil {
						t.Fatal(err)
					}
					nodeID, err := nm.GetNodeIDForNode(name)
					if err != nil {
						t.Fatal(err)
					}
					go func() {
						for seq := uint64(1); ctx.Err() == nil; seq++ {
							if !stop.Load() && !peersDown.Load() {
								writePeerHeartbeat(t, peerDevice, nodeID, seq)
							}
							time.Sleep(heartbeatInterval)
						}
					}()
				}
				for _, name := range []string{"healthy", "dead-before", "dies-during", "dies-after"} {
					startPeer(name)
				}

				startAgent := func() *SBRAgent {
					t.Helper()
					agent := &SBRAgent{
						ctx: ctx, cancel: cancel, nodeName: "me", nodeID: DefaultNodeID,
						heartbeatDevicePath: path, ioTimeout: 2 * time.Second,
						heartbeatInterval: heartbeatInterval, peerCheckInterval: 5 * time.Second,
						staleNodeTimeout: time.Hour, detectOnlyMode: true, lastFailureReset: time.Now(),
						k8sClient: k8sClient, recorder: &record.FakeRecorder{}, recorderObject: &corev1.Node{},
					}
					if err := agent.initializeSBRDevices(); err != nil {
						t.Fatal(err)
					}
					if err := agent.initializeNodeManagers(clusterName, false); err != nil {
						t.Fatal(err)
					}
					agent.peerMonitor = newPeerMonitor(SBRDefaultTimeoutSec, agent.nodeID, agent.nodeManager, logr.Discard())
					go agent.heartbeatLoop()
					go agent.peerMonitorLoop()
					return agent
				}
				agent := startAgent()

				time.Sleep(time.Minute)
				stopped["dead-before"].Store(true)
				time.Sleep(3 * time.Minute)
				expectReports("before the outage", "dead-before", corev1.ConditionTrue)

				down.Store(true)
				peersDown.Store(tc.allHosts)
				if err := agent.deviceCloser.Close(); err != nil { // as the agent does after repeated I/O errors
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				startPeer("joins-during") // its name can only be read from the reopened device
				stopped["dies-during"].Store(true)
				time.Sleep(3 * time.Minute)
				reportUnhealthy("dies-during") // as another agent does
				time.Sleep(6 * time.Minute)
				expectReports("during the outage", "healthy")
				expectReports("during the outage", "dies-after")

				down.Store(false)
				time.Sleep(time.Minute)
				peersDown.Store(false)
				time.Sleep(4 * time.Minute)
				expectReports("after the outage", "healthy")
				expectReports("after the outage", "dies-after")
				expectReports("after the outage", "joins-during")
				expectReports("after the outage", "dead-before", corev1.ConditionTrue)
				expectReports("after the outage", "dies-during", corev1.ConditionTrue)

				stopped["dies-after"].Store(true)
				stopped["joins-during"].Store(true)
				time.Sleep(3 * time.Minute)
				expectReports("peer died after the outage", "dies-after", corev1.ConditionTrue)
				expectReports("peer died after the outage", "joins-during", corev1.ConditionTrue)
				expectReports("peer died after the outage", "healthy")

				restarted := startAgent()
				time.Sleep(3 * time.Minute)
				expectReports("agent restarted", "dead-before", corev1.ConditionTrue)
				expectReports("agent restarted", "healthy")

				cancel()
				time.Sleep(time.Minute) // let the loops stop before the simulated clock does
				_ = restarted.deviceCloser.Close()
				_ = agent.deviceCloser.Close()
			})
		})
	}
}

// badSlotDevice fails every read of one slot, after a delay.
type badSlotDevice struct {
	mocks.BlockDeviceInterface
	offset int64
	delay  time.Duration
}

func (d *badSlotDevice) ReadAt(p []byte, off int64) (int, error) {
	if off == d.offset {
		time.Sleep(d.delay)
		return 0, errors.New("simulated read failure")
	}
	return d.BlockDeviceInterface.ReadAt(p, off)
}

// Reads that fail for one slot must neither hide that another peer is silent nor make a healthy
// peer look silent, however long they take.
func TestPeerMonitorLoop_OneUnreadableSlot(t *testing.T) {
	const badID, deadID, healthyID = 200, 10, 11
	for _, tc := range []struct{ delay, reportedWithin time.Duration }{
		{delay: 2 * time.Second, reportedWithin: 2 * time.Minute}, // the timeout is 105 s
		{delay: 2 * time.Minute, reportedWithin: 30 * time.Minute},
	} {
		t.Run(tc.delay.String(), func(t *testing.T) {
			initTestLogger(t)
			path := createBlockModeDevice(t)
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				agent := &SBRAgent{
					ctx: ctx, cancel: cancel, nodeName: "me", nodeID: DefaultNodeID,
					heartbeatDevicePath: path, ioTimeout: 2 * time.Second,
					heartbeatInterval: 15 * time.Second, peerCheckInterval: 5 * time.Second,
					detectOnlyMode: true, lastFailureReset: time.Now(), k8sClient: fake.NewClientBuilder().Build(),
				}
				if err := agent.initializeSBRDevices(); err != nil {
					t.Fatal(err)
				}
				agent.peerMonitor = newPeerMonitor(SBRDefaultTimeoutSec, agent.nodeID, nil, logr.Discard())
				agent.heartbeatDevice = &badSlotDevice{
					BlockDeviceInterface: agent.heartbeatDevice, offset: agent.slotOffset(badID), delay: tc.delay}

				writePeerHeartbeat(t, agent.rawDevice, deadID, 1)
				go func() {
					for seq := uint64(1); ctx.Err() == nil; seq++ {
						writePeerHeartbeat(t, agent.rawDevice, healthyID, seq)
						time.Sleep(15 * time.Second)
					}
				}()
				go agent.heartbeatLoop() // its successful writes keep the device open
				go agent.peerMonitorLoop()

				start, reported := time.Now(), time.Duration(0)
				for reported == 0 && time.Since(start) < time.Hour {
					time.Sleep(time.Second)
					peers := agent.peerMonitor.getPeerStatus()
					if peer := peers[healthyID]; peer != nil && !peer.IsHealthy {
						t.Fatalf("healthy peer became unhealthy after %s", time.Since(start))
					}
					if peer := peers[deadID]; peer != nil && !peer.IsHealthy {
						reported = time.Since(start)
					}
				}
				if reported == 0 || reported > tc.reportedWithin {
					t.Errorf("silent peer became unhealthy after %s (0s: never), want at most %s", reported, tc.reportedWithin)
				}

				cancel()
				time.Sleep(time.Hour) // let the loops stop before the simulated clock does
				_ = agent.deviceCloser.Close()
			})
		})
	}
}

// Only the time in which this agent looked at a peer's slot counts as silence of the peer.
func TestPeerMonitor_UnobservedTimeIsNotSilence(t *testing.T) {
	const peerID, maxGap = 2, 10 * time.Second
	synctest.Test(t, func(t *testing.T) {
		pm := newPeerMonitor(SBRDefaultTimeoutSec, 1, nil, logr.Discard()) // the timeout is 105 s
		expectHealthy := func(when string, want bool) {
			t.Helper()
			pm.checkPeerLiveness()
			if got := pm.getPeerStatus()[peerID].IsHealthy; got != want {
				t.Errorf("%s: healthy = %v, want %v", when, got, want)
			}
		}
		pm.updatePeer(peerID, 1000, 1)
		pm.recordRead(peerID, false, maxGap)

		time.Sleep(200 * time.Second)
		expectHealthy("slow reads of other slots after this one", true)
		pm.recordRead(peerID, false, maxGap)
		expectHealthy("first look after a long gap", true)

		for range 9 { // 90 s, and the gap counted as 10 s
			time.Sleep(maxGap)
			pm.recordRead(peerID, false, maxGap)
		}
		expectHealthy("silent for less than the timeout", true)
		time.Sleep(maxGap)
		pm.recordRead(peerID, false, maxGap)
		expectHealthy("silent for longer than the timeout", false)

		pm.recordRead(peerID, true, maxGap)
		expectHealthy("a failed read is no recovery", false)

		pm.updatePeer(peerID, 2000, 2)
		pm.recordRead(peerID, false, maxGap)
		for i := range 40 { // 320 s of slow rounds, in which one read in eight fails
			time.Sleep(8 * time.Second)
			pm.recordRead(peerID, i%8 == 4, maxGap)
		}
		expectHealthy("silent, with some failed reads", false)

		pm.updatePeer(peerID, 3000, 3)
		pm.recordRead(peerID, false, maxGap)
		for range 100 {
			time.Sleep(maxGap / 2)
			pm.recordRead(peerID, true, maxGap)
		}
		time.Sleep(maxGap / 2)
		pm.recordRead(peerID, false, maxGap)
		time.Sleep(105 * time.Second)
		pm.recordRead(peerID, false, 105*time.Second)
		expectHealthy("full timeout after the first read that works", true)
		time.Sleep(time.Second)
		pm.recordRead(peerID, false, maxGap)
		expectHealthy("silent since the first read that works", false)
	})
}

const peerName = "peer"

// newPeerNodeClient returns a client for a cluster with the node of one peer.
func newPeerNodeClient() client.Client {
	return fake.NewClientBuilder().WithStatusSubresource(&corev1.Node{}).
		WithObjects(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: peerName}}).Build()
}

// peerSlotDevice calls onRead after each read of the slot of one peer.
type peerSlotDevice struct {
	mocks.BlockDeviceInterface
	offset int64
	reads  int
	onRead func(read int, slot []byte) error
}

func (d *peerSlotDevice) ReadAt(p []byte, off int64) (int, error) {
	n, err := d.BlockDeviceInterface.ReadAt(p, off)
	if off == d.offset && err == nil {
		d.reads++
		err = d.onRead(d.reads, p)
	}
	return n, err
}

// reportTest has an agent that watches one peer. The test plays the peer and another agent.
type reportTest struct {
	t      *testing.T
	agent  *SBRAgent
	onRead func(read int, slot []byte) error // when the agent reads the slot of the peer
	seq    uint64
}

const reportTestPeerID = 10

func runReportTest(t *testing.T, test func(rt *reportTest)) {
	const clusterName = "report-test"
	initTestLogger(t)
	path := createBlockModeDevice(t)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		agent := &SBRAgent{
			ctx: ctx, cancel: cancel, nodeName: "me", nodeID: DefaultNodeID,
			heartbeatDevicePath: path, ioTimeout: 2 * time.Second,
			heartbeatInterval: 15 * time.Second, peerCheckInterval: 5 * time.Second,
			staleNodeTimeout: time.Hour, detectOnlyMode: true, lastFailureReset: time.Now(),
			k8sClient: newPeerNodeClient(),
		}
		if err := agent.initializeSBRDevices(); err != nil {
			t.Fatal(err)
		}
		if err := agent.initializeNodeManagers(clusterName, false); err != nil {
			t.Fatal(err)
		}
		agent.peerMonitor = newPeerMonitor(SBRDefaultTimeoutSec, agent.nodeID, nil, logr.Discard())
		table := sbdprotocol.NewNodeMapTable(clusterName)
		table.Entries[peerName] = &sbdprotocol.NodeMapEntry{
			NodeName: peerName, NodeID: reportTestPeerID, LastSeen: time.Now()}
		table.NodeUsage[reportTestPeerID] = peerName
		data, err := table.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if err := blockformat.NewBlockNodeMapStore(agent.rawDevice, logr.Discard()).Save(data); err != nil {
			t.Fatal(err)
		}
		rt := &reportTest{t: t, agent: agent, onRead: func(int, []byte) error { return nil }}
		agent.heartbeatDevice = &peerSlotDevice{
			BlockDeviceInterface: agent.heartbeatDevice, offset: agent.slotOffset(reportTestPeerID),
			onRead: func(read int, slot []byte) error { return rt.onRead(read, slot) }}

		test(rt)

		cancel()
		time.Sleep(time.Minute) // let the loops stop before the simulated clock does
		_ = agent.deviceCloser.Close()
	})
}

func (rt *reportTest) heartbeat(clockSkew time.Duration) {
	rt.t.Helper()
	rt.seq++
	writePeerHeartbeatAt(rt.t, rt.agent.rawDevice, reportTestPeerID, rt.seq, time.Now().Add(clockSkew))
}

func (rt *reportTest) report(status corev1.ConditionStatus) {
	rt.t.Helper()
	node, _, _, _ := rt.agent.getSBRStorageUnhealthyCondition(peerName)
	if node == nil {
		rt.t.Error("no node")
		return
	}
	if err := rt.agent.setNodeConditionSBRStorageUnhealthyStatus(node, status, "Test", ""); err != nil {
		rt.t.Error(err)
	}
}

func (rt *reportTest) expect(when string, want corev1.ConditionStatus) {
	rt.t.Helper()
	if _, status, _, _ := rt.agent.getSBRStorageUnhealthyCondition(peerName); status != want {
		rt.t.Errorf("%s: condition = %v, want %v", when, status, want)
	}
}

// Another agent reports a peer that this agent sees as healthy. Only heartbeats that the peer
// writes after that may clear the report, whatever the clocks say.
func TestPeerMonitorLoop_ClearsReportOnlyAfterNewHeartbeats(t *testing.T) {
	for _, tc := range []struct {
		name        string
		clockSkew   time.Duration // of the peer
		lateWrite   bool          // the last heartbeat comes after the first read, but before the report
		corruptRead bool          // the second read returns wrong data
		failedReads bool          // every third read fails
		alive       bool          // the peer still writes after the report
		want        corev1.ConditionStatus
	}{
		{name: "dead", want: corev1.ConditionTrue}, // the last heartbeat and the report are in the same second
		{name: "dead, clock ahead", clockSkew: 3 * time.Minute, want: corev1.ConditionTrue},
		{name: "dead, late heartbeat", lateWrite: true, want: corev1.ConditionTrue},
		{name: "dead, late heartbeat, corrupt read", lateWrite: true, corruptRead: true, want: corev1.ConditionTrue},
		{name: "alive", alive: true, want: corev1.ConditionFalse},
		{name: "alive, some reads fail", failedReads: true, alive: true, want: corev1.ConditionFalse},
		{name: "alive, clock behind", clockSkew: -3 * time.Minute, alive: true, want: corev1.ConditionFalse},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runReportTest(t, func(rt *reportTest) {
				time.Sleep(time.Until(time.Now().Truncate(time.Second).Add(1400 * time.Millisecond)))
				rt.heartbeat(tc.clockSkew)
				time.Sleep(500 * time.Millisecond)
				if !tc.lateWrite {
					rt.report(corev1.ConditionTrue)
				}
				rt.onRead = func(read int, slot []byte) error {
					if read == 1 && tc.lateWrite {
						rt.heartbeat(tc.clockSkew)
						rt.report(corev1.ConditionTrue)
					}
					if read == 2 && tc.corruptRead {
						slot[0] ^= 0xff
					}
					if read%3 == 0 && tc.failedReads {
						return errors.New("simulated read failure")
					}
					return nil
				}
				go rt.agent.peerMonitorLoop()
				for range 4 {
					time.Sleep(15 * time.Second)
					if tc.alive {
						rt.heartbeat(tc.clockSkew)
					}
				}
				time.Sleep(10 * time.Second) // less than the timeout, so that this agent did not report the peer itself
				rt.expect("after 70 s", tc.want)
			})
		})
	}
}

// Heartbeats that cleared one report say nothing about the next one. The agent misses the start
// of the second incident, because it cannot read the slot for a while.
func TestPeerMonitorLoop_SecondIncident(t *testing.T) {
	runReportTest(t, func(rt *reportTest) {
		var unreadable atomic.Bool
		rt.onRead = func(int, []byte) error {
			if unreadable.Load() {
				return errors.New("simulated read failure")
			}
			return nil
		}
		rt.heartbeat(0)
		rt.report(corev1.ConditionTrue)
		go rt.agent.heartbeatLoop() // its successful writes keep the device open
		go rt.agent.peerMonitorLoop()
		for range 2 {
			time.Sleep(16 * time.Second)
			rt.heartbeat(0)
		}
		time.Sleep(6 * time.Second) // one round, which clears the report
		rt.expect("first incident", corev1.ConditionFalse)

		unreadable.Store(true)
		time.Sleep(2 * time.Minute)
		rt.report(corev1.ConditionTrue)
		time.Sleep(2 * time.Minute)
		rt.report(corev1.ConditionUnknown)
		unreadable.Store(false)
		time.Sleep(time.Minute)
		rt.expect("second incident", corev1.ConditionUnknown)
	})
}

// The clocks of the agents differ, so a second report can have the transition time of the first.
// The heartbeats that cleared the first one must not clear it too.
func TestPeerMonitorLoop_SecondReportWithSameTime(t *testing.T) {
	runReportTest(t, func(rt *reportTest) {
		var stalled atomic.Bool
		rt.onRead = func(int, []byte) error {
			if stalled.CompareAndSwap(true, false) {
				time.Sleep(2 * time.Minute)
			}
			return nil
		}
		rt.heartbeat(0)
		rt.report(corev1.ConditionTrue)
		_, _, first, _ := rt.agent.getSBRStorageUnhealthyCondition(peerName)
		go rt.agent.peerMonitorLoop()
		for range 2 {
			time.Sleep(16 * time.Second)
			rt.heartbeat(0)
		}
		time.Sleep(4 * time.Second) // one round, which clears the report
		rt.expect("first report", corev1.ConditionFalse)

		stalled.Store(true) // the agent does not see the condition while it is False
		time.Sleep(time.Minute)
		rt.report(corev1.ConditionTrue)
		node, _, _, _ := rt.agent.getSBRStorageUnhealthyCondition(peerName)
		for i := range node.Status.Conditions {
			node.Status.Conditions[i].LastTransitionTime = metav1.NewTime(first)
		}
		if err := rt.agent.k8sClient.Status().Update(rt.agent.ctx, node); err != nil {
			t.Fatal(err)
		}
		time.Sleep(70 * time.Second)
		rt.expect("second report", corev1.ConditionTrue)
	})
}

func TestPeerMonitor_ClockSetBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pm := newPeerMonitor(SBRDefaultTimeoutSec, 1, nil, logr.Discard())
		clock := uint64(time.Hour)
		for i := range uint64(20) {
			if i == 1 {
				clock -= uint64(3 * time.Minute)
			}
			clock += uint64(15 * time.Second)
			pm.updatePeer(2, clock, i+1)
			pm.checkPeerLiveness()
			if !pm.getPeerStatus()[2].IsHealthy {
				t.Fatalf("a peer that writes is unhealthy at heartbeat %d", i+1)
			}
			time.Sleep(15 * time.Second)
		}
	})
}

// A report that another agent makes between the decision to clear and the update must stay.
func TestSetNodeCondition_KeepsNewerReport(t *testing.T) {
	initTestLogger(t)
	agent := &SBRAgent{ctx: t.Context(), k8sClient: newPeerNodeClient()}
	set := func(node *corev1.Node, status corev1.ConditionStatus) error {
		return agent.setNodeConditionSBRStorageUnhealthyStatus(node, status, "Test", "")
	}
	get := func() (*corev1.Node, corev1.ConditionStatus) {
		node, status, _, _ := agent.getSBRStorageUnhealthyCondition(peerName)
		if node == nil {
			t.Fatal("no node")
		}
		return node, status
	}

	node, _ := get()
	if err := set(node, corev1.ConditionUnknown); err != nil {
		t.Fatal(err)
	}
	decidedOn, _ := get()
	other, _ := get()
	if err := set(other, corev1.ConditionTrue); err != nil {
		t.Fatal(err)
	}
	if err := set(decidedOn, corev1.ConditionFalse); !apierrors.IsConflict(err) {
		t.Errorf("clearing on an old node returned %v, want a conflict", err)
	}
	if _, status := get(); status != corev1.ConditionTrue {
		t.Errorf("condition = %v, want True", status)
	}
}

// writePeerHeartbeat writes a heartbeat into the slot of the given node.
func writePeerHeartbeat(t *testing.T, dev *blockdevice.Device, nodeID uint16, sequence uint64) {
	t.Helper()
	writePeerHeartbeatAt(t, dev, nodeID, sequence, time.Now())
}

func writePeerHeartbeatAt(t *testing.T, dev *blockdevice.Device, nodeID uint16, sequence uint64, at time.Time) {
	t.Helper()
	header := sbdprotocol.NewHeartbeat(nodeID, sequence)
	header.Timestamp = uint64(at.UnixNano())
	msg, err := sbdprotocol.MarshalHeartbeat(sbdprotocol.SBDHeartbeatMessage{Header: header})
	if err != nil {
		t.Errorf("marshal heartbeat: %v", err)
		return
	}
	slot := make([]byte, blockformat.BlockSlotSize)
	copy(slot, msg)
	offset := blockformat.BlockHeartbeatRegionOffset + int64(nodeID-1)*blockformat.BlockSlotSize
	if _, err := dev.WriteAt(slot, offset); err != nil {
		t.Errorf("write heartbeat of node %d: %v", nodeID, err)
	}
}
