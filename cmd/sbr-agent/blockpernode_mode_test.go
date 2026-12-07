package main

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"golang.org/x/sys/unix"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/medik8s/storage-based-remediation/v5/internal/agent"
	"github.com/medik8s/storage-based-remediation/v5/internal/hostlock"
)

func TestBlockPerNodePetInterval(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		want    time.Duration
		wantErr bool
	}{
		{name: "below minimum", timeout: time.Second, wantErr: true},
		{name: "just below minimum", timeout: agent.MinWatchdogTimeout - time.Millisecond, wantErr: true},
		{name: "minimum keeps 3:1 margin", timeout: agent.MinWatchdogTimeout, want: agent.MinPetInterval},
		{name: "derived interval", timeout: 8 * time.Second, want: 2 * time.Second},
		{name: "default timeout", timeout: agent.WatchdogTimeoutDefault, want: 15 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := blockPerNodePetInterval(tt.timeout)
			if (err != nil) != tt.wantErr {
				t.Fatalf("blockPerNodePetInterval(%s) error = %v, wantErr %v", tt.timeout, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Fatalf("blockPerNodePetInterval(%s) = %s, want %s", tt.timeout, got, tt.want)
			}
		})
	}
}

func TestAcquireBlockPerNodeHostLockConflictOrUnsupportedKeepsPeerAlive(t *testing.T) {
	for _, acquireErr := range []error{hostlock.ErrConflict, hostlock.ErrUnsupported} {
		t.Run(acquireErr.Error(), func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			var reported []string
			lock, err := acquireBlockPerNodeHostLock(ctx, func() (*hostlock.Lock, error) {
				return nil, acquireErr
			}, func(reason, message string) {
				reported = append(reported, reason)
			}, logr.Discard())
			if lock != nil || err != nil {
				t.Fatalf("lock=%v err=%v, want nil,nil", lock, err)
			}
			// Design §5.11: the conflict must be reported through events,
			// not only through logs.
			if len(reported) != 1 || reported[0] != "LocalAgentConflict" {
				t.Fatalf("reported = %v, want one LocalAgentConflict event", reported)
			}
		})
	}
}

func TestAcquireBlockPerNodeHostLockOtherErrorFails(t *testing.T) {
	acquireErr := errors.New("open failed")
	lock, err := acquireBlockPerNodeHostLock(context.Background(), func() (*hostlock.Lock, error) {
		return nil, acquireErr
	}, nil, logr.Discard())
	if lock != nil || !errors.Is(err, acquireErr) {
		t.Fatalf("lock=%v err=%v, want the acquire error", lock, err)
	}
}

func TestAcquireBlockPerNodeHostLockSuccess(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sbr-executor.lock")
	want, err := hostlock.AcquireAt(path, unix.Flock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = want.Release() }()
	got, err := acquireBlockPerNodeHostLock(context.Background(), func() (*hostlock.Lock, error) {
		return want, nil
	}, nil, logr.Discard())
	if err != nil || got != want {
		t.Fatalf("lock=%v err=%v, want the acquired lock", got, err)
	}
}

func TestStartBlockPerNodeWatchdogMockModes(t *testing.T) {
	tests := []struct {
		name       string
		detectOnly bool
		testOnly   bool
	}{
		{name: "detect only", detectOnly: true},
		{name: "test only", testOnly: true},
		{name: "detect and test", detectOnly: true, testOnly: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			wd, wdCancel, done := startBlockPerNodeWatchdog(
				ctx, "/dev/watchdog", tt.detectOnly, tt.testOnly, nil, logr.Discard())
			if wd == nil || wdCancel == nil || done == nil {
				t.Fatalf("watchdog=%v cancel=%v done=%v, want a feeder", wd, wdCancel, done)
			}
			timeout, err := wd.Timeout()
			if err != nil || timeout != 60*time.Second {
				t.Fatalf("timeout=%s err=%v, want the mock 60s timeout", timeout, err)
			}
			wdCancel()
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("watchdog feeder did not stop")
			}
			_ = wd.Close()
		})
	}
}

func TestStartBlockPerNodeWatchdogInvalidDeviceContinues(t *testing.T) {
	var reported []string
	wd, wdCancel, done := startBlockPerNodeWatchdog(
		context.Background(), "/definitely/not/a/watchdog", false, false,
		func(reason, message string) {
			reported = append(reported, reason)
		}, logr.Discard())
	if wd != nil || wdCancel != nil || done != nil {
		t.Fatalf("watchdog=%v cancel=%v done=%v, want no watchdog coverage", wd, wdCancel, done)
	}
	// Design §5.11: losing watchdog coverage must be reported through
	// events, not only through logs.
	if len(reported) != 1 || reported[0] != "WatchdogDeviceInvalid" {
		t.Fatalf("reported = %v, want one WatchdogDeviceInvalid event", reported)
	}
}

// The lifecycle reporter publishes a Warning Event on the agent's own Node
// (design §5.11). A missing client, Node name or namespace disables it
// silently.
func TestAgentLifecycleEventReporter(t *testing.T) {
	if report := agentLifecycleEventReporter(nil, "node", "ns", logr.Discard()); report == nil {
		t.Fatal("a nil client must still return a usable no-op reporter")
	}

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	report := agentLifecycleEventReporter(c, "agent-node", "sbr-test", logr.Discard())
	report("LocalAgentConflict", "host lock is held by another process")

	events := &corev1.EventList{}
	if err := c.List(context.Background(), events, client.InNamespace("sbr-test")); err != nil {
		t.Fatal(err)
	}
	if len(events.Items) != 1 {
		t.Fatalf("events = %d, want 1", len(events.Items))
	}
	event := events.Items[0]
	if event.Reason != "LocalAgentConflict" ||
		event.InvolvedObject.Kind != "Node" || event.InvolvedObject.Name != "agent-node" ||
		event.Type != corev1.EventTypeWarning {
		t.Fatalf("event = %+v, want a LocalAgentConflict warning on the agent Node", event)
	}
}
