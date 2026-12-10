package watcher

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/medik8s/storage-based-remediation/v5/internal/blockpernode"
)

func defaultTiming() blockpernode.ProbeTiming {
	return blockpernode.ProbeTiming{ProbeInterval: metav1.Duration{Duration: 5 * time.Second}, IOTimeout: metav1.Duration{Duration: 15 * time.Second}, MaxConsecutiveFailures: 7}
}

func TestExpiryUsesContinuousCompletedProgress(t *testing.T) {
	const expiry = 81 * time.Second
	const poll = 5 * time.Second
	const firstPoll = ((expiry + poll - 1) / poll) * poll
	timing := defaultTiming()
	start := time.Now()
	for _, initial := range []corev1.ConditionStatus{corev1.ConditionFalse, corev1.ConditionUnknown, ""} {
		t.Run(string(initial), func(t *testing.T) {
			var condition *corev1.NodeCondition
			if initial != "" {
				condition = &corev1.NodeCondition{Status: initial}
			}
			var e Evidence
			for elapsed := time.Duration(0); elapsed < expiry; elapsed += poll {
				if status, _ := e.Observe(start.Add(elapsed), 40, timing, condition); status != "" {
					t.Fatalf("early expiry at %s", elapsed)
				}
			}
			if status, reason := e.Observe(start.Add(expiry), 40, timing, condition); status != corev1.ConditionTrue || reason != "HeartbeatTimeout" {
				t.Fatalf("threshold result %s %s", status, reason)
			}
		})
	}
	var e Evidence
	condition := &corev1.NodeCondition{Status: corev1.ConditionFalse}
	for elapsed := time.Duration(0); elapsed < expiry; elapsed += poll {
		e.Observe(start.Add(elapsed), 40, timing, condition)
	}
	if status, _ := e.Observe(start.Add(expiry), 41, timing, condition); status != "" || e.Classification != "Progressing" {
		t.Fatal("advance did not precede boundary expiry")
	}
	e.Reset("Restart")
	first := time.Duration(0)
	for elapsed := time.Duration(0); elapsed <= firstPoll; elapsed += poll {
		if status, _ := e.Observe(start.Add(elapsed), 40, timing, condition); status == corev1.ConditionTrue {
			first = elapsed
			break
		}
	}
	if first != firstPoll {
		t.Fatalf("first fixed poll=%s, want %s", first, firstPoll)
	}
}

func TestExpiryDiscardsEarlierRecoveryAdvances(t *testing.T) {
	for _, priorStatus := range []corev1.ConditionStatus{corev1.ConditionTrue, corev1.ConditionFalse} {
		t.Run(string(priorStatus), func(t *testing.T) {
			timing := defaultTiming()
			now := time.Now()
			condition := &corev1.NodeCondition{Status: priorStatus}
			var evidence Evidence
			evidence.Observe(now, 95, timing, condition)
			evidence.Observe(now.Add(5*time.Second), 97, timing, condition)
			progress := now.Add(10 * time.Second)
			evidence.Observe(progress, 99, timing, condition)
			for elapsed := 5 * time.Second; elapsed < 81*time.Second; elapsed += 5 * time.Second {
				if status, _ := evidence.Observe(progress.Add(elapsed), 99, timing, condition); status != "" || evidence.advances != 2 {
					t.Fatalf("repeat at %s changed status=%s or advances=%d", elapsed, status, evidence.advances)
				}
			}
			expiry := progress.Add(81 * time.Second)
			want := corev1.ConditionTrue
			if priorStatus == corev1.ConditionTrue {
				want = ""
			}
			if status, _ := evidence.Observe(expiry, 99, timing, condition); status != want || evidence.Classification != "Expired" ||
				evidence.advances != 0 || !evidence.baseline || evidence.completed != 99 || evidence.progress != progress {
				t.Fatalf("expiry status=%s, evidence=%+v", status, evidence)
			}
			condition.Status = corev1.ConditionTrue
			for index, sequence := range []uint64{101, 102, 103} {
				want := corev1.ConditionStatus("")
				if index == 2 {
					want = corev1.ConditionFalse
				}
				if status, _ := evidence.Observe(expiry.Add(time.Duration(index+1)*5*time.Second), sequence, timing, condition); status != want {
					t.Fatalf("advance %d produced %s, want %s", index+1, status, want)
				}
			}
		})
	}
}

func TestRecoveryCanRetryAfterAQualifiedRead(t *testing.T) {
	timing := defaultTiming()
	start := time.Now()
	condition := &corev1.NodeCondition{Status: corev1.ConditionTrue}
	var e Evidence
	for i, sequence := range []uint64{10, 11, 12, 13} {
		status, reason := e.Observe(start.Add(time.Duration(i)*5*time.Second), sequence, timing, condition)
		if i == 3 && (status != corev1.ConditionFalse || reason != "Recovered") {
			t.Fatalf("qualified recovery = %s %s", status, reason)
		}
	}
	// A repeated completion may request a retry. Publication must retain the
	// original qualifying time instead of renewing the report deadline.
	status, reason := e.Observe(start.Add(20*time.Second), 13, timing, condition)
	if status != corev1.ConditionFalse || reason != "Recovered" {
		t.Fatalf("retry = %s %s, want recovery", status, reason)
	}
	// Once the condition is false, the same evidence does not need a patch.
	condition.Status = corev1.ConditionFalse
	if status, _ := e.Observe(start.Add(25*time.Second), 13, timing, condition); status != "" {
		t.Fatalf("recovery repeated after condition changed: %s", status)
	}
}

func TestRecoveryRequiresThreeDistinctAdvances(t *testing.T) {
	timing := defaultTiming()
	start := time.Now()
	for _, initial := range []corev1.ConditionStatus{corev1.ConditionTrue, corev1.ConditionUnknown, ""} {
		var condition *corev1.NodeCondition
		if initial != "" {
			condition = &corev1.NodeCondition{Status: initial}
		}
		var e Evidence
		for i, sequence := range []uint64{1, 2, 2, 4, 5} {
			status, reason := e.Observe(start.Add(time.Duration(i)*5*time.Second), sequence, timing, condition)
			if i < 4 && status != "" {
				t.Fatalf("early recovery at %d", i)
			}
			if i == 4 {
				want := "HeartbeatProgressObserved"
				if initial == corev1.ConditionTrue {
					want = "Recovered"
				}
				if status != corev1.ConditionFalse || reason != want || e.advances != 3 {
					t.Fatalf("recovery %s %s count=%d", status, reason, e.advances)
				}
			}
		}
	}
}

func TestPendingRecoveryCannotOverrideExpiry(t *testing.T) {
	timing := defaultTiming()
	start := time.Now()
	condition := &corev1.NodeCondition{Status: corev1.ConditionTrue}
	var evidence Evidence
	for index, sequence := range []uint64{40, 41, 42, 43} {
		status, _ := evidence.Observe(start.Add(time.Duration(index)*timing.ProbeInterval.Duration), sequence, timing, condition)
		if index == 3 && status != corev1.ConditionFalse {
			t.Fatal("three advances did not qualify recovery")
		}
	}
	progress := evidence.progress
	for now := progress.Add(timing.ProbeInterval.Duration); now.Before(progress.Add(timing.Expiry())); now = now.Add(timing.ProbeInterval.Duration) {
		evidence.Observe(now, 43, timing, condition)
	}
	if status, _ := evidence.Observe(progress.Add(timing.Expiry()), 43, timing, condition); status != "" || evidence.Classification != "Expired" || evidence.recoveryPending || evidence.advances != 0 {
		t.Fatalf("pending recovery survived expiry: status=%s evidence=%+v", status, evidence)
	}
	if status, _ := evidence.Observe(progress.Add(timing.Expiry()+timing.ProbeInterval.Duration), 43, timing, condition); status == corev1.ConditionFalse {
		t.Fatal("the expired recovery returned on a repeated completion")
	}
}

func TestGapsDecreaseAndRestartDiscardEvidence(t *testing.T) {
	timing := defaultTiming()
	start := time.Now()
	condition := &corev1.NodeCondition{Status: corev1.ConditionTrue}
	var e Evidence
	e.Observe(start, 10, timing, condition)
	e.Observe(start.Add(5*time.Second), 11, timing, condition)
	e.Observe(start.Add(10*time.Second), 12, timing, condition)
	e.Observe(start.Add(15*time.Second), 1, timing, condition)
	if e.baseline || e.advances != 0 || e.Reason != "SequenceDecreased" {
		t.Fatal("decrease retained evidence")
	}
	e.Observe(start.Add(20*time.Second), 2, timing, condition)
	if e.advances != 0 {
		t.Fatal("new baseline earned recovery credit")
	}
	e.Observe(start.Add(31*time.Second), 100, timing, condition)
	if e.advances != 0 {
		t.Fatal("gap retained evidence")
	}
	e.Reset("ReadError")
	for i, sequence := range []uint64{100, 101, 102} {
		if status, _ := e.Observe(start.Add(time.Duration(40+i*5)*time.Second), sequence, timing, condition); status != "" {
			t.Fatal("restart reused recovery credit")
		}
	}
}
