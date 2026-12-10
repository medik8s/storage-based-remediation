package blockpernode

import (
	"context"
	"crypto/x509"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
)

// Every classification row of the AGT-05 decision table (design 5.5) must
// have a test producing the stated result.
func TestClassifyRequestErrorRows(t *testing.T) {
	newStatus := func(code int) error {
		return &apierrors.StatusError{ErrStatus: metav1.Status{Code: int32(code)}}
	}
	rows := []struct {
		name string
		err  error
		want APIReachability
	}{
		{"not found is reachable", apierrors.NewNotFound(
			v1alpha1.GroupVersion.WithResource("storagebasedremediations").GroupResource(), "x"), APIReached},
		{"429 is reachable", newStatus(429), APIReached},
		{"5xx is reachable", newStatus(500), APIReached},
		{"server timeout response is reachable", newStatus(504), APIReached},
		{"unauthorized is degradation", newStatus(401), APIDegraded},
		{"forbidden is degradation", newStatus(403), APIDegraded},
		{"certificate validation is degradation", &x509.UnknownAuthorityError{}, APIDegraded},
		{"client configuration is degradation", errors.New("open /var/run/secrets/tokens: no such file"), APIDegraded},
		{"connection refused is unreachable", &net.OpError{
			Op: "dial", Net: "tcp",
			Err: errors.New("connection refused"),
		}, APIUnreachable},
		{"DNS failure is unreachable", &net.DNSError{Err: "no such host", Name: "kubernetes.default"}, APIUnreachable},
		{"network deadline is unreachable", context.DeadlineExceeded, APIUnreachable},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			got, _ := classifyRequestError(row.err)
			if got != row.want {
				t.Fatalf("classification = %q, want %q", got, row.want)
			}
		})
	}
}

func apiOutageTestScheme(t *testing.T) *runtime.Scheme {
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
	apiOutageTestNodeName = "node-a"
	apiOutageTestBaseline = "uid-baseline"
)

func apiOutageTestNode(uid string) *corev1.Node {
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", UID: types.UID(uid)}}
}

// LiveAPICheck with real client paths: the small CR list for reachability,
// the own Node for identity.
func TestLiveAPICheckIdentityAndReachability(t *testing.T) {
	scheme := apiOutageTestScheme(t)
	base := apiOutageTestNode(apiOutageTestBaseline)

	cases := []struct {
		name      string
		node      *corev1.Node
		baseline  string
		intercept interceptor.Funcs
		wantReach APIReachability
		wantMiss  bool
	}{
		{
			name: "empty CR list and matching Node are reached",
			node: base, baseline: apiOutageTestBaseline,
			wantReach: APIReached,
		},
		{
			name: "Node absent is an identity mismatch on a reached API",
			node: nil, baseline: apiOutageTestBaseline,
			wantReach: APIReached, wantMiss: true,
		},
		{
			name: "Node name reuse is an identity mismatch",
			node: apiOutageTestNode("uid-replacement"), baseline: apiOutageTestBaseline,
			wantReach: APIReached, wantMiss: true,
		},
		{
			name: "empty baseline compares nothing",
			node: apiOutageTestNode("uid-replacement"), baseline: "",
			wantReach: APIReached,
		},
		{
			name: "transport-level list failure is unreachable",
			node: base, baseline: apiOutageTestBaseline,
			intercept: interceptor.Funcs{List: func(
				ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption,
			) error {
				return &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
			}},
			wantReach: APIUnreachable,
		},
		{
			name: "transport-level Node read failure is the fresher evidence",
			node: base, baseline: apiOutageTestBaseline,
			intercept: interceptor.Funcs{Get: func(
				ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
			) error {
				return context.DeadlineExceeded
			}},
			wantReach: APIUnreachable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(tc.intercept)
			if tc.node != nil {
				builder = builder.WithObjects(tc.node)
			}
			c := builder.Build()
			res := LiveAPICheck(context.Background(), c, "node-a", "ns", tc.baseline, logr.Discard())
			if res.Reachability != tc.wantReach {
				t.Fatalf("reachability = %q, want %q (detail: %s)", res.Reachability, tc.wantReach, res.Detail)
			}
			if res.IdentityMismatch != tc.wantMiss {
				t.Fatalf("identity mismatch = %t, want %t (detail: %s)", res.IdentityMismatch, tc.wantMiss, res.Detail)
			}
		})
	}
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func apiOutageTracker(
	check func(context.Context) APICheckResult, grace, step time.Duration,
) (*APIOutageTracker, *fakeClock) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	return &APIOutageTracker{
		Check: check, GracePeriod: grace, Interval: step,
		Now: clock.Now, Log: logr.Discard(),
	}, clock
}

func reachedCheck(context.Context) APICheckResult {
	return APICheckResult{Reachability: APIReached}
}

func unreachableCheck(context.Context) APICheckResult {
	return APICheckResult{Reachability: APIUnreachable, Detail: "connection refused"}
}

func degradedCheck(context.Context) APICheckResult {
	return APICheckResult{Reachability: APIDegraded, Detail: "authorization failure"}
}

func identityMismatchCheck(context.Context) APICheckResult {
	return APICheckResult{Reachability: APIReached, IdentityMismatch: true, Detail: "node replaced"}
}

// The API is unavailable, and the combined outage holds only after the
// configured grace period of uninterrupted unavailability.
func TestOutageTrackerCombinedWindowNeedsSustainedUnavailability(t *testing.T) {
	const grace = 5 * time.Minute
	const step = 10 * time.Second
	tracker, clock := apiOutageTracker(unreachableCheck, grace, step)
	ctx := context.Background()

	if apiUnreachable, combined := tracker.Outage(ctx); !apiUnreachable || combined {
		t.Fatalf("first evaluation = unavailable=%t combined=%t; want unavailable, window open", apiUnreachable, combined)
	}
	evals := int(grace / step)
	for i := 0; i < evals-1; i++ {
		clock.Advance(step)
		if _, combined := tracker.Outage(ctx); combined {
			t.Fatal("the combined outage matured before the grace period")
		}
	}
	clock.Advance(step)
	if apiUnreachable, combined := tracker.Outage(ctx); !apiUnreachable || !combined {
		t.Fatalf("sustained outage = unavailable=%t combined=%t; want both true", apiUnreachable, combined)
	}
}

// Any reached classification resets the window; the clock never resumes
// where the previous unavailability left it.
func TestOutageTrackerReachedCheckResetsWindow(t *testing.T) {
	const grace = 5 * time.Minute
	const step = 10 * time.Second
	check := unreachableCheck
	tracker, clock := apiOutageTracker(func(ctx context.Context) APICheckResult { return check(ctx) }, grace, step)
	ctx := context.Background()

	tracker.Outage(ctx) // window opens
	evals := int(grace/step) - 1
	for i := 0; i < evals; i++ {
		clock.Advance(step)
		if _, combined := tracker.Outage(ctx); combined {
			t.Fatal("the window matured before the grace")
		}
	}
	check = reachedCheck
	clock.Advance(step)
	if apiUnreachable, combined := tracker.Outage(ctx); apiUnreachable || combined {
		t.Fatal("a reached evaluation did not reset the window")
	}
	// Unavailable again needs the full grace: the clock did not resume.
	check = unreachableCheck
	clock.Advance(step)
	tracker.Outage(ctx) // the window reopens with the new outage
	for i := 0; i < evals; i++ {
		clock.Advance(step)
		if _, combined := tracker.Outage(ctx); combined {
			t.Fatal("the reset window matured early - the clock resumed where unavailability left it")
		}
	}
	clock.Advance(step)
	if _, combined := tracker.Outage(ctx); !combined {
		t.Fatal("the sustained new outage never matured")
	}
}

// Degradations and identity mismatches are never outage evidence: both
// reset the window exactly like a reached check.
func TestOutageTrackerDegradationAndIdentityMismatchNeverTrigger(t *testing.T) {
	for name, check := range map[string]func(context.Context) APICheckResult{
		"degradation":       degradedCheck,
		"identity mismatch": identityMismatchCheck,
	} {
		t.Run(name, func(t *testing.T) {
			tracker, clock := apiOutageTracker(check, 2*time.Minute, 10*time.Second)
			for i := 0; i < 30; i++ {
				clock.Advance(10 * time.Second)
				if _, combined := tracker.Outage(context.Background()); combined {
					t.Fatalf("%s matured a combined outage", name)
				}
			}
		})
	}
}

// A pause of at least two intervals means the storage evaluation recovered
// while the loop stopped calling: the accumulated window resets, and the
// next outage needs its own full grace.
func TestOutageTrackerStorageRecoveryResetsWindow(t *testing.T) {
	const grace = 4 * time.Minute
	const step = 10 * time.Second
	tracker, clock := apiOutageTracker(unreachableCheck, grace, step)
	ctx := context.Background()

	tracker.Outage(ctx)
	evals := int(grace/step) - 1
	for i := 0; i < evals; i++ {
		clock.Advance(step)
		tracker.Outage(ctx)
	}
	clock.Advance(20 * time.Minute) // storage recovered: the loop stopped calling
	clock.Advance(step)             // storage failed again: a new outage period
	apiUnreachable, combined := tracker.Outage(ctx)
	if !apiUnreachable {
		t.Fatal("a fresh outage must be unavailable")
	}
	if combined {
		t.Fatal("the new outage inherited the previous period's window")
	}
	for i := 0; i < evals; i++ {
		clock.Advance(step)
		if _, combined := tracker.Outage(ctx); combined {
			t.Fatal("the reset window matured early")
		}
	}
	clock.Advance(step)
	if _, combined := tracker.Outage(ctx); !combined {
		t.Fatal("the sustained new outage never matured")
	}
}

// Storage-only loss is never a combined outage (the API check reports
// reached). API-only loss never runs an evaluation at all - the provider is
// invoked only while storage is unhealthy, which
// TestBlockPerNodeRebootLoopProbesAPIOnlyWhenStorageUnhealthy covers: the
// storage and API clocks stay independent.
func TestOutageTrackerStorageOnlyLossNeverCombines(t *testing.T) {
	tracker, clock := apiOutageTracker(reachedCheck, time.Minute, 10*time.Second)
	for i := 0; i < 30; i++ {
		clock.Advance(10 * time.Second)
		if apiUnreachable, combined := tracker.Outage(context.Background()); apiUnreachable || combined {
			t.Fatalf("a reached API reported unavailable=%t combined=%t", apiUnreachable, combined)
		}
	}
}

// The classification is reported on state change only - never per
// evaluation - and the recovery of a reported state is reported once.
func TestOutageTrackerReportsOnStateChangeOnly(t *testing.T) {
	checks := []func(context.Context) APICheckResult{
		unreachableCheck, unreachableCheck, unreachableCheck,
		reachedCheck, reachedCheck,
		degradedCheck,
	}
	i := -1
	var reports []APICheckResult
	tracker, clock := apiOutageTracker(func(ctx context.Context) APICheckResult {
		i++
		return checks[i](ctx)
	}, time.Minute, 30*time.Second)
	tracker.Report = func(res APICheckResult) { reports = append(reports, res) }

	for range checks {
		clock.Advance(30 * time.Second)
		tracker.Outage(context.Background())
	}
	if len(reports) != 3 { // Unreachable, recovery, Degraded
		t.Fatalf("reports = %d (%+v), want 3 (one per state change)", len(reports), reports)
	}
	if reports[0].Reachability != APIUnreachable ||
		reports[1].Reachability != APIReached || reports[2].Reachability != APIDegraded {
		t.Fatalf("reported states = %+v", reports)
	}
}

// A missing check is never outage evidence.
func TestOutageTrackerWithoutCheckReportsNothing(t *testing.T) {
	tracker, _ := apiOutageTracker(nil, time.Minute, 10*time.Second)
	if apiUnreachable, combined := tracker.Outage(context.Background()); apiUnreachable || combined {
		t.Fatal("a nil check must never report outage inputs")
	}
}
