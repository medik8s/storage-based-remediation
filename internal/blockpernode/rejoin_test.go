package blockpernode

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
	"github.com/medik8s/storage-based-remediation/v5/internal/bootunit"
	"github.com/medik8s/storage-based-remediation/v5/internal/noderestrictions"
)

type fakeArmingClearer struct{ cleared bool }

func (f *fakeArmingClearer) ClearArmingState(context.Context) error {
	f.cleared = true
	return nil
}

// failingArmingKeeper fails the first clear and records the retries.
type failingArmingKeeper struct {
	armed      *bootunit.ArmingState
	failClears int
	cleared    bool
}

func (f *failingArmingKeeper) ReadArmingState(context.Context) (*bootunit.ArmingState, error) {
	return f.armed, nil
}

func (f *failingArmingKeeper) ClearArmingState(ctx context.Context) error {
	if f.failClears == 0 {
		f.cleared = true
		return nil
	}
	f.failClears--
	return errors.New("journal busy")
}

func rejoinTestScheme(t *testing.T) *runtime.Scheme {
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

func rejoinTestNode() *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: "worker-0", UID: "node-uid",
			Annotations: map[string]string{bootunit.RejoinCordonAnnotation: "owned"},
		},
		Spec: corev1.NodeSpec{Unschedulable: true},
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: bootunit.RejoinConditionType, Status: corev1.ConditionTrue},
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		}},
	}
}

func TestRejoinReleaserReleasesKeyedCordon(t *testing.T) {
	scheme := rejoinTestScheme(t)
	node := rejoinTestNode()
	c := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&corev1.Node{}).WithObjects(node).Build()
	journal := &fakeArmingClearer{}
	releaser := &RejoinReleaser{
		Client: c, NodeName: node.Name, NodeUID: string(node.UID), Journal: journal,
		RecoveryPeriod: 5 * time.Minute,
		HealthyFor:     func() (time.Duration, bool) { return 10 * time.Minute, true },
		Log:            logr.Discard(),
	}
	released, err := releaser.Release(context.Background())
	if err != nil || !released {
		t.Fatalf("release = %v, %v", released, err)
	}
	live := &corev1.Node{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: node.Name}, live); err != nil {
		t.Fatal(err)
	}
	if live.Spec.Unschedulable {
		t.Fatal("node still cordoned")
	}
	if _, ok := live.Annotations[bootunit.RejoinCordonAnnotation]; ok {
		t.Fatal("cordon ownership annotation was not removed")
	}
	if ConditionTypeExists(live, bootunit.RejoinConditionType) {
		t.Fatal("SBRRejoinPending condition was not removed")
	}
	if !journal.cleared {
		t.Fatal("arming state was not cleared")
	}
}

func TestRejoinReleaserGuards(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*corev1.Node) []client.Object
		health func() (time.Duration, bool)
	}{
		{
			name: "not cordoned",
			mutate: func(n *corev1.Node) []client.Object {
				n.Spec.Unschedulable = false
				return nil
			},
			health: healthyFor(10 * time.Minute),
		},
		{
			name: "no ownership key",
			mutate: func(n *corev1.Node) []client.Object {
				delete(n.Annotations, bootunit.RejoinCordonAnnotation)
				return nil
			},
			health: healthyFor(10 * time.Minute),
		},
		{
			name: "foreign node uid",
			mutate: func(n *corev1.Node) []client.Object {
				n.UID = "other-uid"
				return nil
			},
			health: healthyFor(10 * time.Minute),
		},
		{
			name: "out of service taint",
			mutate: func(n *corev1.Node) []client.Object {
				n.Spec.Taints = []corev1.Taint{{Key: outOfServiceTaint}}
				return nil
			},
			health: healthyFor(10 * time.Minute),
		},
		{
			name: "claimed by CR",
			mutate: func(n *corev1.Node) []client.Object {
				return []client.Object{&v1alpha1.StorageBasedRemediation{
					ObjectMeta: metav1.ObjectMeta{Name: n.Name, Namespace: "sbr"},
				}}
			},
			health: healthyFor(10 * time.Minute),
		},
		{
			name:   "storage not healthy long enough",
			mutate: func(*corev1.Node) []client.Object { return nil },
			health: healthyFor(time.Minute),
		},
		{
			name:   "storage health unknown",
			mutate: func(*corev1.Node) []client.Object { return nil },
			health: func() (time.Duration, bool) { return 0, false },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node := rejoinTestNode()
			objects := append([]client.Object{node}, tc.mutate(node)...)
			c := fake.NewClientBuilder().WithScheme(rejoinTestScheme(t)).
				WithStatusSubresource(&corev1.Node{}).WithObjects(objects...).Build()
			releaser := &RejoinReleaser{
				Client: c, NodeName: node.Name, NodeUID: "node-uid", Journal: &fakeArmingClearer{},
				RecoveryPeriod: 5 * time.Minute, HealthyFor: tc.health, Log: logr.Discard(),
			}
			released, err := releaser.Release(context.Background())
			if err != nil || released {
				t.Fatalf("release = %v, %v; want no release", released, err)
			}
		})
	}
}

func healthyFor(d time.Duration) func() (time.Duration, bool) {
	return func() (time.Duration, bool) { return d, true }
}

func ConditionTypeExists(node *corev1.Node, conditionType string) bool {
	for _, condition := range node.Status.Conditions {
		if string(condition.Type) == conditionType {
			return true
		}
	}
	return false
}

// A remediation CR owning the cordon (the noderestrictions owner record)
// postpones the release, and so does an owner record that cannot be decoded:
// unknown ownership never releases (design: the release postpones while a
// cordon owner is present).
func TestRejoinReleaserPostponesOnCordonOwnerRecord(t *testing.T) {
	scheme := rejoinTestScheme(t)
	for _, tc := range []struct {
		name  string
		value string
	}{
		{name: "owned cordon", value: `{"cordonOwnerUID":"11111111-1111-4111-8111-111111111111"}`},
		{name: "malformed owner record", value: "not-json"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := rejoinTestNode()
			node.Annotations[noderestrictions.AnnotationKey] = tc.value
			c := fake.NewClientBuilder().WithScheme(scheme).
				WithStatusSubresource(&corev1.Node{}).WithObjects(node).Build()
			journal := &fakeArmingClearer{}
			releaser := &RejoinReleaser{
				Client: c, NodeName: node.Name, NodeUID: string(node.UID), Journal: journal,
				RecoveryPeriod: 5 * time.Minute,
				HealthyFor:     func() (time.Duration, bool) { return 10 * time.Minute, true },
				Log:            logr.Discard(),
			}

			released, err := releaser.Release(context.Background())

			if err != nil || released {
				t.Fatalf("release = %v, %v; want no release while a CR owns the cordon", released, err)
			}
			live := &corev1.Node{}
			if err := c.Get(context.Background(), client.ObjectKey{Name: node.Name}, live); err != nil {
				t.Fatal(err)
			}
			if !live.Spec.Unschedulable {
				t.Fatal("the boot unit cordon was released under a CR-owned restriction")
			}
			if journal.cleared {
				t.Fatal("the arming state was cleared despite the owned cordon")
			}
		})
	}
}

// An empty owner record (all restrictions released) does not hold the rejoin.
func TestRejoinReleaserIgnoresEmptyOwnerRecord(t *testing.T) {
	scheme := rejoinTestScheme(t)
	node := rejoinTestNode()
	node.Annotations[noderestrictions.AnnotationKey] = `{}`
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1.Node{}).WithObjects(node).Build()
	journal := &fakeArmingClearer{}
	releaser := &RejoinReleaser{
		Client: c, NodeName: node.Name, NodeUID: string(node.UID), Journal: journal,
		RecoveryPeriod: 5 * time.Minute,
		HealthyFor:     func() (time.Duration, bool) { return 10 * time.Minute, true },
		Log:            logr.Discard(),
	}

	released, err := releaser.Release(context.Background())

	if err != nil || !released {
		t.Fatalf("release = %v, %v; an empty owner record must not hold the rejoin", released, err)
	}
}

// An unverified Node binding postpones the release: a same-named replacement
// Node must never be uncordoned on identity borrowed from the name.
func TestRejoinReleaserPostponesOnUnknownIdentity(t *testing.T) {
	scheme := rejoinTestScheme(t)
	node := rejoinTestNode()
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1.Node{}).WithObjects(node).Build()
	releaser := &RejoinReleaser{
		Client: c, NodeName: node.Name, NodeUID: "", Journal: &fakeArmingClearer{},
		RecoveryPeriod: 5 * time.Minute,
		HealthyFor:     func() (time.Duration, bool) { return 10 * time.Minute, true },
		Log:            logr.Discard(),
	}

	released, err := releaser.Release(context.Background())

	if err != nil || released {
		t.Fatalf("release = %v, %v; want postponement on unknown identity", released, err)
	}
	if !node.Spec.Unschedulable {
		t.Fatal("the keyed cordon was released without a verified Node UID")
	}
}

// A remediation CR that appears after the first claim check but before the
// spec write must stop the release: the design requires a fresh check before
// each write, and CR creation does not change the Node resource version.
func TestRejoinReleaserStopsWhenACRAppearsBeforeTheWrite(t *testing.T) {
	scheme := rejoinTestScheme(t)
	node := rejoinTestNode()
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1.Node{}).WithObjects(node).Build()
	releaser := &RejoinReleaser{
		Client: c, NodeName: node.Name, NodeUID: string(node.UID), Journal: &fakeArmingClearer{},
		RecoveryPeriod: 5 * time.Minute,
		HealthyFor:     func() (time.Duration, bool) { return 10 * time.Minute, true },
		Log:            logr.Discard(),
	}
	// Intercept the path after the status write: the CR appears while the
	// condition removal is in flight.
	releaser.beforeFinalWrite = func(ctx context.Context) {
		if releaser.injected {
			return
		}
		releaser.injected = true
		cr := &v1alpha1.StorageBasedRemediation{ObjectMeta: metav1.ObjectMeta{Name: node.Name}}
		if err := c.Create(ctx, cr); err != nil {
			t.Fatal(err)
		}
	}

	released, err := releaser.Release(context.Background())

	if err != nil || released {
		t.Fatalf("release = %v, %v; the fresh claim check must stop the release", released, err)
	}
	live := &corev1.Node{}
	if err := c.Get(context.Background(), client.ObjectKey{Name: node.Name}, live); err != nil {
		t.Fatal(err)
	}
	if !live.Spec.Unschedulable {
		t.Fatal("the keyed cordon was removed although a remediation CR names the Node")
	}
}

// A failed arming cleanup is retried on the next cycle even though the Node
// is already schedulable; completion is reported only after the cleanup
// succeeds, and only the decision recorded for this Node is cleared.
func TestRejoinReleaserRetriesArmingCleanupAfterCordonRelease(t *testing.T) {
	scheme := rejoinTestScheme(t)
	node := rejoinTestNode()
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&corev1.Node{}).
		WithObjects(func() *corev1.Node {
			n := rejoinTestNode()
			n.Spec.Unschedulable = false
			n.Annotations = map[string]string{}
			return n
		}()).
		Build()
	journal := &failingArmingKeeper{armed: &bootunit.ArmingState{
		Version: 1, Phase: bootunit.PhaseArmed, NodeUID: string(node.UID), IncidentID: "inc-1",
	}, failClears: 1}
	releaser := &RejoinReleaser{
		Client: c, NodeName: node.Name, NodeUID: string(node.UID), Journal: journal,
		RecoveryPeriod: 5 * time.Minute,
		HealthyFor:     func() (time.Duration, bool) { return 10 * time.Minute, true },
		Log:            logr.Discard(),
	}

	// First cycle: the Node is already schedulable (cordon released in an
	// earlier cycle) and the cleanup fails - the release stays unfinished.
	released, err := releaser.Release(context.Background())
	if err != nil || released {
		t.Fatalf("release = %v, %v; a failed cleanup must not report a finished release", released, err)
	}
	if journal.cleared {
		t.Fatal("the keeper must not report success on the failed clear")
	}
	// Second cycle: the cleanup retries and completes; only now does the
	// release finish.
	released, err = releaser.Release(context.Background())
	if err != nil || !released {
		t.Fatalf("release = %v, %v; the retried cleanup must complete the release", released, err)
	}
	if !journal.cleared {
		t.Fatal("the retried cleanup did not clear the arming state")
	}
}
