package blockpernode

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
)

// Every classification row of the reachability decision table must have a
// test producing the stated result, in both the value and the pointer form
// the error types can arrive in.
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
		{"certificate validation is degradation, pointer form", &x509.UnknownAuthorityError{}, APIDegraded},
		{"certificate validation is degradation, value form", x509.UnknownAuthorityError{}, APIDegraded},
		{"expired certificate is degradation", &x509.CertificateInvalidError{
			Reason: x509.Expired, Detail: "expired",
		}, APIDegraded},
		{"TLS-wrapped certificate failure is degradation", &tls.CertificateVerificationError{
			Err: x509.UnknownAuthorityError{},
		}, APIDegraded},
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
	return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: apiOutageTestNodeName, UID: types.UID(uid)}}
}

// LiveAPICheck classifies the RAW probe's first HTTP response and the
// identity matrix: any response but an authorization failure is a reached
// API; transport-level failures classify by cause; the own Node is read and
// bound to the baseline only when the API answered.
func TestLiveAPICheckProbeAndIdentity(t *testing.T) {
	scheme := apiOutageTestScheme(t)
	base := apiOutageTestNode(apiOutageTestBaseline)

	type checkCase struct {
		name      string
		outcome   APIProbeOutcome
		node      *corev1.Node
		baseline  string
		intercept *interceptor.Funcs
		wantReach APIReachability
		wantMiss  bool
	}
	responded := func(status int) APIProbeOutcome {
		return APIProbeOutcome{Responded: true, StatusCode: status}
	}
	transport := func(err error) APIProbeOutcome { return APIProbeOutcome{Err: err} }
	// row builds the common shape: the own Node present and matched.
	row := func(name string, outcome APIProbeOutcome, want APIReachability) checkCase {
		return checkCase{name: name, outcome: outcome, node: base,
			baseline: apiOutageTestBaseline, wantReach: want}
	}
	cases := []checkCase{
		row("success is reached", responded(200), APIReached),
		row("not found is reached", responded(404), APIReached),
		row("429 is reached - the first response is the evidence", responded(429), APIReached),
		row("5xx is reached", responded(503), APIReached),
		row("unauthorized is degradation", responded(401), APIDegraded),
		row("forbidden is degradation", responded(403), APIDegraded),
		row("transport failure is unreachable",
			transport(&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}),
			APIUnreachable),
		{
			name:      "Node absent is an identity mismatch on a reached API",
			outcome:   responded(200),
			baseline:  apiOutageTestBaseline,
			wantReach: APIReached, wantMiss: true,
		},
		{
			name:      "Node name reuse is an identity mismatch",
			outcome:   responded(200),
			node:      apiOutageTestNode("uid-replacement"),
			baseline:  apiOutageTestBaseline,
			wantReach: APIReached, wantMiss: true,
		},
		{
			name:      "empty baseline compares nothing",
			outcome:   responded(200),
			node:      apiOutageTestNode("uid-replacement"),
			wantReach: APIReached,
		},
		{
			name:     "transport-level Node read failure is the fresher evidence",
			outcome:  responded(200),
			node:     base,
			baseline: apiOutageTestBaseline,
			intercept: &interceptor.Funcs{Get: func(
				ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption,
			) error {
				return context.DeadlineExceeded
			}},
			wantReach: APIUnreachable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(scheme)
			if tc.intercept != nil {
				builder = builder.WithInterceptorFuncs(*tc.intercept)
			}
			if tc.node != nil {
				builder = builder.WithObjects(tc.node)
			}
			c := builder.Build()
			var p APIProbe
			if tc.outcome.Responded {
				p = func(context.Context) APIProbeOutcome { return responded(tc.outcome.StatusCode) }
			} else {
				p = func(context.Context) APIProbeOutcome { return tc.outcome }
			}
			res := LiveAPICheck(context.Background(), p, c, apiOutageTestNodeName, tc.baseline, logr.Discard())
			if res.Reachability != tc.wantReach {
				t.Fatalf("reachability = %q, want %q (detail: %s)", res.Reachability, tc.wantReach, res.Detail)
			}
			if res.IdentityMismatch != tc.wantMiss {
				t.Fatalf("identity mismatch = %t, want %t (detail: %s)", res.IdentityMismatch, tc.wantMiss, res.Detail)
			}
		})
	}
}

// The production probe talks to a real HTTP server: the first response is
// preserved (a 429 with no retry ladder), an untrusted certificate is a
// degradation, and a refused connection is unavailability.
func TestNewHTTPProbeFirstResponseAndTLSClassification(t *testing.T) {
	// A responding server: any status reaches, the probe performs exactly
	// one request - a storm of retries would show up as several handler
	// hits for the 429.
	requests := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	probe, err := NewHTTPProbe(&rest.Config{Host: srv.URL, BearerToken: "token"}, "ns")
	if err != nil {
		t.Fatal(err)
	}
	outcome := probe(context.Background())
	if !outcome.Responded || outcome.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("probe outcome = %+v; want the first 429 response preserved", outcome)
	}
	if requests > 2 { // one probe, at most a redundant connection attempt
		t.Fatalf("handler hits = %d; the retry ladder ran", requests)
	}

	// An untrusted certificate is a degradation, never outage evidence.
	tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer tlsSrv.Close()
	tlsProbe, err := NewHTTPProbe(&rest.Config{Host: tlsSrv.URL}, "ns")
	if err != nil {
		t.Fatal(err)
	}
	outcome = tlsProbe(context.Background())
	if outcome.Responded {
		t.Fatal("a self-signed certificate produced an HTTP response")
	}
	if reach, _ := classifyRequestError(outcome.Err); reach != APIDegraded {
		t.Fatalf("untrusted certificate classified as %q, want degraded", reach)
	}

	// A refused connection is unavailability.
	closed := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	closedURL := closed.URL
	closed.Close()
	refusedProbe, err := NewHTTPProbe(&rest.Config{Host: closedURL}, "ns")
	if err != nil {
		t.Fatal(err)
	}
	outcome = refusedProbe(context.Background())
	if outcome.Responded {
		t.Fatal("a refused connection produced an HTTP response")
	}
	if reach, _ := classifyRequestError(outcome.Err); reach != APIUnreachable {
		t.Fatalf("connection refused classified as %q, want unreachable", reach)
	}
}

type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time          { return c.now }
func (c *fakeClock) Advance(d time.Duration) { c.now = c.now.Add(d) }

func apiOutageTracker(check func(context.Context) APICheckResult, grace time.Duration) (*APIOutageTracker, *fakeClock) {
	clock := &fakeClock{now: time.Unix(1000, 0)}
	return &APIOutageTracker{
		Check: check, GracePeriod: grace,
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
	tracker, clock := apiOutageTracker(unreachableCheck, grace)
	ctx := context.Background()

	if apiUnreachable, combined := tracker.Outage(ctx, true); !apiUnreachable || combined {
		t.Fatalf("first evaluation = unavailable=%t combined=%t; want unavailable, window open", apiUnreachable, combined)
	}
	evals := int(grace / step)
	for i := 0; i < evals-1; i++ {
		clock.Advance(step)
		if _, combined := tracker.Outage(ctx, true); combined {
			t.Fatal("the combined outage matured before the grace period")
		}
	}
	clock.Advance(step)
	if apiUnreachable, combined := tracker.Outage(ctx, true); !apiUnreachable || !combined {
		t.Fatalf("sustained outage = unavailable=%t combined=%t; want both true", apiUnreachable, combined)
	}
}

// Any reached classification resets the window; the clock never resumes
// where the previous unavailability left it.
func TestOutageTrackerReachedCheckResetsWindow(t *testing.T) {
	const grace = 5 * time.Minute
	const step = 10 * time.Second
	check := unreachableCheck
	tracker, clock := apiOutageTracker(func(ctx context.Context) APICheckResult { return check(ctx) }, grace)
	ctx := context.Background()

	tracker.Outage(ctx, true) // window opens
	evals := int(grace/step) - 1
	for i := 0; i < evals; i++ {
		clock.Advance(step)
		if _, combined := tracker.Outage(ctx, true); combined {
			t.Fatal("the window matured before the grace")
		}
	}
	check = reachedCheck
	clock.Advance(step)
	if apiUnreachable, combined := tracker.Outage(ctx, true); apiUnreachable || combined {
		t.Fatal("a reached evaluation did not reset the window")
	}
	// Unavailable again needs the full grace: the clock did not resume.
	check = unreachableCheck
	clock.Advance(step)
	tracker.Outage(ctx, true) // the window reopens with the new outage
	for i := 0; i < evals; i++ {
		clock.Advance(step)
		if _, combined := tracker.Outage(ctx, true); combined {
			t.Fatal("the reset window matured early - the clock resumed where unavailability left it")
		}
	}
	clock.Advance(step)
	if _, combined := tracker.Outage(ctx, true); !combined {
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
			tracker, clock := apiOutageTracker(check, 2*time.Minute)
			for i := 0; i < 30; i++ {
				clock.Advance(10 * time.Second)
				if _, combined := tracker.Outage(context.Background(), true); combined {
					t.Fatalf("%s matured a combined outage", name)
				}
			}
		})
	}
}

// A healthy storage verdict runs NO reachability request at all and clears
// the accumulated window explicitly - even a single healthy evaluation
// between two unhealthy ones resets the combined window, because the
// outage requires both sides at once.
func TestOutageTrackerHealthyEvaluationResetsWindowAndRunsNoCheck(t *testing.T) {
	const grace = 4 * time.Minute
	const step = 10 * time.Second
	checks := 0
	tracker, clock := apiOutageTracker(func(context.Context) APICheckResult {
		checks++
		return unreachableCheck(context.Background())
	}, grace)
	ctx := context.Background()

	tracker.Outage(ctx, true)
	evals := int(grace/step) - 1
	for i := 0; i < evals; i++ {
		clock.Advance(step)
		tracker.Outage(ctx, true)
	}
	// Storage recovers for a single evaluation: no check may run, no inputs
	// may survive.
	healthyChecks := checks
	if apiUnreachable, combined := tracker.Outage(ctx, false); apiUnreachable || combined {
		t.Fatalf("healthy evaluation = unavailable=%t combined=%t; both must reset", apiUnreachable, combined)
	}
	if checks != healthyChecks {
		t.Fatal("a healthy storage verdict ran a reachability request")
	}
	// Storage fails again: the fresh window needs the full grace.
	clock.Advance(step)
	if apiUnreachable, combined := tracker.Outage(ctx, true); !apiUnreachable || combined {
		t.Fatalf("new outage = unavailable=%t combined=%t; want a fresh window", apiUnreachable, combined)
	}
	for i := 0; i < evals; i++ {
		clock.Advance(step)
		if _, combined := tracker.Outage(ctx, true); combined {
			t.Fatal("the reset window matured early")
		}
	}
	clock.Advance(step)
	if _, combined := tracker.Outage(ctx, true); !combined {
		t.Fatal("the sustained new outage never matured")
	}
}

// Storage-only loss is never a combined outage (the API check reports
// reached, and the storage verdict arrives explicitly on every evaluation).
func TestOutageTrackerStorageOnlyLossNeverCombines(t *testing.T) {
	tracker, clock := apiOutageTracker(reachedCheck, time.Minute)
	for i := 0; i < 30; i++ {
		clock.Advance(10 * time.Second)
		if apiUnreachable, combined := tracker.Outage(context.Background(), true); apiUnreachable || combined {
			t.Fatalf("a reached API reported unavailable=%t combined=%t", apiUnreachable, combined)
		}
	}
}

// The classification is reported on state change only - never per
// evaluation - and the recovery of a reported state is reported once, also
// when the recovery arrives as a healthy storage verdict.
func TestOutageTrackerReportsOnStateChangeOnly(t *testing.T) {
	checks := []func(context.Context) APICheckResult{
		unreachableCheck, unreachableCheck, unreachableCheck,
		reachedCheck, reachedCheck,
		degradedCheck,
	}
	i := -1
	steps := make([]bool, 0, len(checks))
	for range checks {
		steps = append(steps, true)
	}
	steps = append(steps, false) // storage recovery ends the window
	var reports []APICheckResult
	tracker, clock := apiOutageTracker(func(ctx context.Context) APICheckResult {
		i++
		return checks[i](ctx)
	}, time.Minute)
	tracker.Report = func(res APICheckResult) { reports = append(reports, res) }

	for _, unhealthy := range steps {
		clock.Advance(10 * time.Second)
		tracker.Outage(context.Background(), unhealthy)
	}
	if len(reports) != 4 { // Unreachable, recovery, Degraded, recovery
		t.Fatalf("reports = %d (%+v), want 4 (one per state change)", len(reports), reports)
	}
	if reports[0].Reachability != APIUnreachable || reports[1].Reachability != APIReached ||
		reports[2].Reachability != APIDegraded || reports[3].Reachability != APIReached {
		t.Fatalf("reported states = %+v", reports)
	}
}

// A missing check is never outage evidence.
func TestOutageTrackerWithoutCheckReportsNothing(t *testing.T) {
	tracker, _ := apiOutageTracker(nil, time.Minute)
	for _, unhealthy := range []bool{true, false} {
		if apiUnreachable, combined := tracker.Outage(context.Background(), unhealthy); apiUnreachable || combined {
			t.Fatal("a nil check must never report outage inputs")
		}
	}
}
