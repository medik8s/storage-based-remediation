package watcher

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

type recoveryPatch struct {
	at        time.Time
	condition corev1.NodeCondition
}

type recoveryConflictClient struct {
	client.Client
	t         *testing.T
	conflict  bool
	patches   []recoveryPatch
	successes int
}

func (c *recoveryConflictClient) Status() client.SubResourceWriter {
	return &recoveryConflictStatus{SubResourceWriter: c.Client.Status(), owner: c}
}

type recoveryConflictStatus struct {
	client.SubResourceWriter
	owner *recoveryConflictClient
}

func (c *recoveryConflictStatus) Patch(ctx context.Context, object client.Object, patch client.Patch, options ...client.SubResourcePatchOption) error {
	c.owner.t.Helper()
	data, err := patch.Data(object)
	if err != nil {
		c.owner.t.Fatal(err)
	}
	proposed := &corev1.Node{}
	if err := json.Unmarshal(data, proposed); err != nil {
		c.owner.t.Fatal(err)
	}
	condition := blockpernode.Condition(proposed)
	if condition == nil {
		c.owner.t.Fatal("status patch omitted the storage condition")
	}
	c.owner.patches = append(c.owner.patches, recoveryPatch{at: time.Now(), condition: *condition})
	if c.owner.conflict {
		unrelated := &corev1.Node{}
		if err := c.owner.Client.Get(ctx, client.ObjectKeyFromObject(object), unrelated); err != nil {
			c.owner.t.Fatal(err)
		}
		unrelated.Annotations["test.example/conflict"] = strconv.Itoa(len(c.owner.patches))
		if err := c.owner.Client.Update(ctx, unrelated); err != nil {
			c.owner.t.Fatal(err)
		}
	}
	err = c.SubResourceWriter.Patch(ctx, object, patch, options...)
	if c.owner.conflict && !apierrors.IsConflict(err) {
		c.owner.t.Fatalf("expected a resource-version conflict, received %v", err)
	}
	if err == nil {
		c.owner.successes++
	}
	return err
}

func pendingRecoveryRuntime(t *testing.T) (*testRuntime, *recoveryConflictClient, *identityReader, time.Time) {
	t.Helper()
	r, counted, reader := identityFixture(t)
	timing := r.Assignment.Targets[0].Timing
	timing.ProbeInterval.Duration = time.Second
	timing.IOTimeout.Duration = time.Second
	c := &recoveryConflictClient{Client: counted.Client, t: t, conflict: true}
	r.Client = c
	storeIdentityNode(t, r, c.Client, func(node *corev1.Node) {
		node.Status.Conditions = []corev1.NodeCondition{{Type: corev1.NodeConditionType(blockpernode.StorageCondition), Status: corev1.ConditionTrue, Reason: "StorageFailure", LastTransitionTime: metav1.NewTime(time.Unix(1200, 0))}}
	})
	reader.set(testProducer, 40)
	startIdentityRuntime(t, r)
	identityBaseline(t, r, reader)
	for sequence := uint64(41); sequence <= 43; sequence++ {
		reader.set(testProducer, sequence)
		identityPoll(r)
	}
	qualified := reader.times[len(reader.times)-1]
	if len(c.patches) == 0 || c.patches[0].condition.Status != corev1.ConditionFalse {
		t.Fatal("three advances did not attempt recovery")
	}
	return r, c, reader, qualified
}

func TestPendingRecoveryRetriesKeepOriginalDecisionTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c, _, qualified := pendingRecoveryRuntime(t)
		timing := r.Assignment.Targets[0].Timing
		time.Sleep(timing.Gap() + timing.ProbeInterval.Duration)
		synctest.Wait()
		if !time.Now().Before(qualified.Add(timing.Expiry())) {
			t.Fatal("the retry check did not precede expiry")
		}
		for _, attempt := range c.patches {
			if attempt.condition.Status == corev1.ConditionFalse && !attempt.condition.LastTransitionTime.Time.Equal(qualified) {
				t.Fatalf("recovery retry changed decision time: patch=%s original=%s attempted=%s", attempt.condition.LastTransitionTime.Time, qualified, attempt.at)
			}
		}
		c.conflict = false
		time.Sleep(timing.Gap() + timing.ProbeInterval.Duration)
		synctest.Wait()
		if condition := blockpernode.Condition(identityStoredNode(t, c.Client)); condition == nil || condition.Status != corev1.ConditionTrue {
			t.Fatalf("repeated reads renewed the expired recovery report: %+v", condition)
		}
	})
}

func TestPendingRecoveryCannotRecoverAfterExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, c, reader, qualified := pendingRecoveryRuntime(t)
		timing := r.Assignment.Targets[0].Timing
		time.Sleep(timing.Expiry() + timing.Gap())
		synctest.Wait()
		if latest := reader.times[len(reader.times)-1]; latest.Before(qualified.Add(timing.Expiry())) {
			t.Fatalf("the watcher did not read through expiry: latest=%s progress=%s", latest, qualified)
		}
		if c.successes != 0 {
			t.Fatal("a status patch succeeded while conflicts continued")
		}
		c.conflict = false
		time.Sleep(timing.Gap() + timing.ProbeInterval.Duration)
		synctest.Wait()
		current := identityStoredNode(t, c.Client)
		condition := blockpernode.Condition(current)
		if condition == nil || condition.Status != corev1.ConditionTrue {
			t.Fatalf("recovery survived a full expiry interval: %+v", condition)
		}
		order, ok := blockpernode.CurrentOrder(current)
		if c.successes == 0 || !ok || order.FailureProducer != testProducer || order.FailureSequence != 44 || order.FailureRevision == "" || order.CompletedSequence != 0 {
			t.Fatalf("expiry did not persist a failure after conflicts stopped: successes=%d order=%+v", c.successes, order)
		}
	})
}
