package watcher

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
	"github.com/medik8s/storage-based-remediation/v5/internal/sbdprotocol"
)

func TestWatcherReportsCompleteRawReadAfterDecodeFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		r, c := runtimeFixture("target")
		target := &r.Assignment.Targets[0]
		target.Probe.ClaimName = "probe-claim"
		target.Probe.StorageClassName = "raw-block"
		target.Probe.StorageClassUID = "class-uid"
		r.readers[target.UID] = testReadFunc(func() (sbdprotocol.PerNodeHeartbeat, error) {
			return sbdprotocol.PerNodeHeartbeat{}, blockpernode.ErrHeartbeatDecode
		})
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: "watcher-pod", Namespace: "sbr", UID: r.PodUID,
				Labels: map[string]string{blockpernode.ConfigurationUIDLabel: string(r.Assignment.ConfigUID)}},
			Spec: corev1.PodSpec{NodeName: "watcher-host"},
		}
		if err := c.Create(ctx, pod); err != nil {
			t.Fatal(err)
		}
		ready := corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue, Reason: "ContainersReady"}
		pod.Status.Conditions = []corev1.PodCondition{ready}
		if err := c.Status().Update(ctx, pod); err != nil {
			t.Fatal(err)
		}
		r.PodKey = client.ObjectKeyFromObject(pod)
		done := make(chan struct{})
		go func() {
			defer close(done)
			r.Run(ctx)
		}()
		defer func() {
			cancel()
			<-done
		}()
		time.Sleep(storageVisibilityAllowance + 5*target.Timing.ProbeInterval.Duration)
		synctest.Wait()
		if err := c.Get(ctx, r.PodKey, pod); err != nil {
			t.Fatal(err)
		}
		if len(pod.Status.Conditions) != 2 || !reflect.DeepEqual(pod.Status.Conditions[0], ready) {
			t.Fatalf("Pod readiness changed: %+v", pod.Status.Conditions)
		}
		stored := pod.Status.Conditions[1]
		if stored.Type != blockpernode.StorageReadValidated || stored.Status != corev1.ConditionTrue || stored.Reason != blockpernode.RawReadSucceeded {
			t.Fatalf("complete raw read did not produce a successful receipt: %+v", stored)
		}
		var receipt blockpernode.RawReadReceipt
		if err := json.Unmarshal([]byte(stored.Message), &receipt); err != nil || receipt.ConfigurationUID != r.Assignment.ConfigUID ||
			receipt.StorageClassUID != target.Probe.StorageClassUID || receipt.ClaimUID != target.Probe.ClaimUID || receipt.TargetNodeUID != target.UID {
			t.Fatalf("wrong receipt identity: %+v %v", receipt, err)
		}
		if _, err := r.publishReadReceipt(ctx, readReceipt{data: receipt, completed: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if err := c.Get(ctx, r.PodKey, pod); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(pod.Status.Conditions[1], stored) {
			t.Fatal("a later failed attempt replaced the accepted success")
		}
	})
}
