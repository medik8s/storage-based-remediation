package watcher

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

func TestWatcherFirstPublicationWithAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS is required for real API checks")
	}
	environment := &envtest.Environment{}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	}()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := client.NewWithWatch(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	kube, err := kubernetes.NewForConfig(config)
	if err != nil {
		t.Fatal(err)
	}
	for _, report := range []string{"expiry", "timeout", "recovery"} {
		for _, agentPresent := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/agent=%t", report, agentPresent), func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				name := fmt.Sprintf("first-%s-agent-%t", report, agentPresent)
				annotation := ` {"revision":"agent-local-failure","unhealthy":true,"sequence":45} `
				node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"example.test/unrelated": "keep"}, Annotations: map[string]string{blockpernode.GroupAnnotation: "group", "example.test/unrelated": "keep"}}, Spec: corev1.NodeSpec{Unschedulable: true, Taints: []corev1.Taint{{Key: "example.test/unrelated", Effect: corev1.TaintEffectNoSchedule}}}}
				if agentPresent {
					node.Annotations[blockpernode.AgentObservationAnnotation] = annotation
				}
				if err := c.Create(ctx, node); err != nil {
					t.Fatal(err)
				}
				owner, _ := json.Marshal(blockpernode.ConfigurationOwner{Version: 1, NodeUID: node.UID, ConfigUID: "config-uid", OwnershipGeneration: "generation", Phase: blockpernode.Active})
				assignment, _ := json.Marshal(blockpernode.HeartbeatAssignment{NodeUID: node.UID, ConfigUID: "config-uid", AgentPodUID: "agent-pod", ClaimUID: "claim", WatcherPodUID: "watcher", Generation: "first"})
				node.Annotations[blockpernode.OwnerAnnotation] = string(owner)
				node.Annotations[blockpernode.AssignmentAnnotation] = string(assignment)
				if err := c.Update(ctx, node); err != nil {
					t.Fatal(err)
				}
				initialStatus := corev1.ConditionFalse
				if report == "recovery" {
					initialStatus = corev1.ConditionTrue
				}
				node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeConditionType(blockpernode.StorageCondition), Status: initialStatus, Reason: "InitialStorageState", Message: "Keep existing details when the status is unchanged", LastHeartbeatTime: metav1.NewTime(time.Unix(1234, 0)), LastTransitionTime: metav1.NewTime(time.Unix(1200, 0))}, {Type: corev1.NodeReady, Status: corev1.ConditionTrue, Reason: "KubeletReady", Message: "ready"}}
				if err := c.Status().Update(ctx, node); err != nil {
					t.Fatal(err)
				}
				initial := node.DeepCopy()
				if _, present := node.Annotations[blockpernode.StorageOrderAnnotation]; present {
					t.Fatal("fixture inserted an ordering annotation")
				}
				stream, err := c.Watch(ctx, &corev1.NodeList{}, &client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: node.ResourceVersion, FieldSelector: "metadata.name=" + name}})
				if err != nil {
					t.Fatal(err)
				}
				defer stream.Stop()
				target := blockpernode.WatcherTarget{Name: name, UID: node.UID, OwnershipGeneration: "generation", Timing: &blockpernode.ProbeTiming{ProbeInterval: metav1.Duration{Duration: 50 * time.Millisecond}, IOTimeout: metav1.Duration{Duration: 25 * time.Millisecond}, MaxConsecutiveFailures: 2}, Probe: &blockpernode.ProbeMapping{AgentPodUID: "agent-pod", ClaimUID: "claim", DevicePath: "/dev/test-probe"}}
				state := NewNodeState()
				synchronized := make(chan struct{})
				go func() { state.Synchronize(ctx, kube); close(synchronized) }()
				for {
					current, _, available := state.Snapshot(name)
					if available && current != nil {
						break
					}
					select {
					case <-ctx.Done():
						t.Fatal("Node Watch did not synchronize")
					case <-time.After(time.Millisecond):
					}
				}
				counted := &countedClient{Client: c}
				r := &Runtime{Assignment: blockpernode.WatcherTargets{Version: 1, ConfigUID: "config-uid", Group: "group", Targets: []blockpernode.WatcherTarget{target}}, PodUID: "watcher", Nodes: state, Client: counted, Log: logr.Discard()}
				reader := &identityReader{}
				reader.set(testProducer, 0)
				reads := make(chan sbdprotocol.PerNodeHeartbeat, 64)
				release := make(chan struct{})
				var blocked atomic.Bool
				r.openDevice = func(string) (probeDevice, error) {
					return testDevice{testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
						if blocked.Load() {
							<-release
						}
						frame, err := reader.Read()
						select {
						case reads <- frame:
						default:
						}
						return frame, err
					})}, nil
				}
				finished := make(chan struct{})
				started := time.Now()
				go func() { r.Run(ctx); close(finished) }()
				defer func() { cancel(); close(release); <-finished; <-synchronized }()
				waitRead := func(completed uint64) {
					t.Helper()
					for {
						select {
						case frame := <-reads:
							if frame.CompletedSequence == completed {
								return
							}
						case <-ctx.Done():
							t.Fatal("watcher did not read the selected heartbeat")
						}
					}
				}
				waitRead(0)
				if time.Since(started) <= storageVisibilityAllowance {
					t.Fatal("baseline read started before visibility ended")
				}
				if counted.patches.Load() != 0 {
					t.Fatal("baseline caused a PATCH")
				}
				if report == "recovery" {
					for completed := uint64(1); completed <= 3; completed++ {
						reader.set(testProducer, completed)
						waitRead(completed)
						if completed < 3 && counted.patches.Load() != 0 {
							t.Fatal("recovery used fewer than three distinct advances")
						}
					}
				} else if report == "timeout" {
					blocked.Store(true)
				}
				select {
				case event := <-stream.ResultChan():
					current, ok := event.Object.(*corev1.Node)
					if !ok {
						t.Fatalf("unexpected Watch object: %+v", event)
					}
					raw, present := current.Annotations[blockpernode.StorageOrderAnnotation]
					order, valid := blockpernode.CurrentOrder(current)
					condition := blockpernode.Condition(current)
					if !present || raw == "" || !valid || condition == nil {
						t.Fatalf("Watch event lacks atomic publication: order=%+v condition=%+v", order, condition)
					}
					if report == "recovery" {
						if condition.Status != corev1.ConditionFalse || condition.Reason != "Recovered" || order.CompletedProducer != testProducer || order.CompletedSequence != 3 || order.FailureRevision != "" {
							t.Fatalf("first recovery: condition=%+v order=%+v", condition, order)
						}
					} else {
						reason := "HeartbeatTimeout"
						if report == "timeout" {
							reason = "ProbeReadTimeout"
						}
						if condition.Status != corev1.ConditionTrue || condition.Reason != reason || order.FailureRevision == "" || order.FailureProducer != testProducer || order.FailureSequence != 1 {
							t.Fatalf("first failure: condition=%+v order=%+v", condition, order)
						}
					}
					actual, present := current.Annotations[blockpernode.AgentObservationAnnotation]
					if present != agentPresent || (present && actual != annotation) {
						t.Fatalf("agent annotation changed: present=%t value=%q", present, actual)
					}
					if !reflect.DeepEqual(current.Spec, initial.Spec) || !reflect.DeepEqual(current.Labels, initial.Labels) || current.Annotations["example.test/unrelated"] != "keep" {
						t.Fatal("runtime publication changed unrelated Node data")
					}
					var ready *corev1.NodeCondition
					for i := range current.Status.Conditions {
						if current.Status.Conditions[i].Type == corev1.NodeReady {
							ready = &current.Status.Conditions[i]
						}
					}
					if ready == nil || !reflect.DeepEqual(*ready, initial.Status.Conditions[1]) {
						t.Fatal("runtime publication changed the Ready condition")
					}
					persisted := &corev1.Node{}
					if err := c.Get(ctx, client.ObjectKey{Name: name}, persisted); err != nil {
						t.Fatal(err)
					}
					if persisted.Annotations[blockpernode.StorageOrderAnnotation] != raw || !reflect.DeepEqual(blockpernode.Condition(persisted), condition) {
						t.Fatal("Watch publication differs from the stored Node")
					}
				case <-ctx.Done():
					t.Fatal("watcher did not persist its first report")
				}
			})
		}
	}
}
