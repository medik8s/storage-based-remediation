package blockpernode

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
)

// apiCheckTimeout bounds each live reachability and identity request
// (design §5.5: "an authenticated API request with a time limit").
const apiCheckTimeout = 10 * time.Second

// APIReachability is the classification of one live API check
// (AGT-05 / RHWA-2069, design §5.5). Any API-server response means reached:
// the API answered, so a reset cannot be authorized on that request alone
// and the unavailability interval resets. Credential, certificate,
// client-configuration and authorization failures are degradations - a
// misconfigured or locked-out agent must never manufacture outage evidence.
// Only transport-level failures classify the API as unreachable.
type APIReachability string

const (
	APIReached     APIReachability = "Reached"
	APIDegraded    APIReachability = "Degraded"
	APIUnreachable APIReachability = "Unreachable"
)

// APICheckResult is one evaluation of the API: the reachability
// classification and whether the Node identity check found the own Node
// absent or replaced. An identity mismatch is reported distinctly and is
// never outage evidence (design §5.9: node identity must be shown, not
// assumed).
type APICheckResult struct {
	Reachability     APIReachability
	IdentityMismatch bool
	Detail           string
}

// LiveAPICheck performs the bounded, authenticated API evaluation. The
// reachability request lists a single SBR remediation CR from the agent's
// namespace: success and an empty result mean reachable, and the CR being
// absent alone is never evidence of unavailability. When the API answered
// at all, the identity request reads the own Node by name and compares its
// UID with the baseline recorded at enrollment, so a replacement Node that
// reuses the name is caught instead of trusted.
func LiveAPICheck(
	ctx context.Context,
	c client.Client,
	nodeName, namespace, baselineNodeUID string,
	log logr.Logger,
) APICheckResult {
	listCtx, cancel := context.WithTimeout(ctx, apiCheckTimeout)
	defer cancel()
	res := APICheckResult{Reachability: APIReached}
	list := &v1alpha1.StorageBasedRemediationList{}
	if err := c.List(listCtx, list, client.InNamespace(namespace), client.Limit(1)); err != nil {
		res.Reachability, res.Detail = classifyRequestError(err)
	}
	// The identity check only runs when the API answered the first request:
	// a Node read cannot add knowledge through a broken transport. When the
	// Node read itself fails at transport level, it is the fresher evidence
	// and reclassifies the evaluation as unreachable.
	if res.Reachability == APIReached && nodeName == "" {
		res.Detail = "the API answered; the identity check is skipped without a node name"
	}
	if res.Reachability == APIReached && nodeName != "" {
		res.IdentityMismatch, res.Reachability, res.Detail =
			checkNodeIdentity(ctx, c, nodeName, baselineNodeUID, res.Detail)
	}
	if res.Reachability == APIUnreachable {
		log.V(1).Info("The live API check classified the API as unreachable", "detail", res.Detail)
	}
	return res
}

// checkNodeIdentity reads the own Node and reports whether it is absent or
// was replaced. It returns the identity verdict plus the reachability and
// detail the result carries overall (a transport-level Node read failure is
// fresher evidence than the answered first request).
func checkNodeIdentity(
	ctx context.Context,
	c client.Client,
	nodeName, baselineNodeUID, priorDetail string,
) (mismatch bool, reachability APIReachability, detail string) {
	getCtx, cancel := context.WithTimeout(ctx, apiCheckTimeout)
	defer cancel()
	node := &corev1.Node{}
	switch err := c.Get(getCtx, client.ObjectKey{Name: nodeName}, node); {
	case err == nil:
		if baselineNodeUID != "" && string(node.UID) != baselineNodeUID {
			return true, APIReached,
				fmt.Sprintf("the Node object was replaced: the name %q now carries UID %q, expected %q",
					nodeName, string(node.UID), baselineNodeUID)
		}
		return false, APIReached, priorDetail
	case apierrors.IsNotFound(err):
		return true, APIReached, fmt.Sprintf("the Node object %q is absent", nodeName)
	default:
		if class, classDetail := classifyRequestError(err); class == APIUnreachable {
			return false, APIUnreachable, classDetail
		}
		// The Node read degraded (for example an authorization change); the
		// first response still proves the transport path.
		return false, APIReached, priorDetail
	}
}

// classifyRequestError maps one request error to the classification rows of
// the AGT-05 decision table:
//
//	success, empty result or NotFound      -> reached
//	429 or any other API-server response   -> reached (cannot authorize a reset)
//	credential/certificate/config/authz    -> degraded, never an outage trigger
//	connection failure or network deadline -> unreachable
func classifyRequestError(err error) (APIReachability, string) {
	var status *apierrors.StatusError
	if errors.As(err, &status) {
		// The API server produced an HTTP response. Authorization failures
		// are a degradation; every other response - empty, NotFound,
		// 429, 5xx, a server-side timeout - is a reached API: the API
		// answered, so the reset cannot be authorized on it, and the
		// unavailability interval resets (design §5.5).
		if apierrors.IsUnauthorized(err) || apierrors.IsForbidden(err) {
			return APIDegraded, fmt.Sprintf("authorization failure: %v", err)
		}
		return APIReached, fmt.Sprintf("the API responded: %v", err)
	}
	// Certificate validation failures are a degradation, and must be
	// classified before the transport net.Error check: they arrive wrapped
	// in the same *url.Error the transport failures use.
	var unknownAuthority *x509.UnknownAuthorityError
	var hostnameError *x509.HostnameError
	var constraintViolation *x509.ConstraintViolationError
	if errors.As(err, &unknownAuthority) || errors.As(err, &hostnameError) ||
		errors.As(err, &constraintViolation) {
		return APIDegraded, fmt.Sprintf("certificate validation failure: %v", err)
	}
	// Transport-level failures - dial, DNS, network deadline. *url.Error
	// implements net.Error, so plain transport wrappers land here too.
	var netErr net.Error
	var dnsErr *net.DNSError
	if errors.As(err, &netErr) || errors.As(err, &dnsErr) ||
		errors.Is(err, context.DeadlineExceeded) {
		return APIUnreachable, fmt.Sprintf("connection failure or network deadline: %v", err)
	}
	// Client-configuration failures and anything unclassifiable are a
	// degradation: unknown never proves an outage, and a reset always needs
	// affirmative fresh evidence.
	return APIDegraded, fmt.Sprintf("client configuration failure: %v", err)
}

// APIOutageTracker turns the live reachability checks into the API-loss
// inputs of the reset decision table (AGT-05). It is the combined-outage
// state machine: invoked only while storage is unhealthy (the evaluation
// loop's contract - a healthy probe never runs an API check), it performs
// one live check per evaluation, opens the combined-outage window when
// storage unhealthy and API unavailable are observed together, and resets
// the window when either side recovers - a reached, degraded or
// identity-mismatch evaluation clears both clocks, and so does a pause of
// at least two intervals between evaluations (the storage evaluation
// recovered while the loop stopped calling).
//
// The clocks are in memory by design: the budget ledger is what keeps an
// agent restart from gaining a second attempt in one outage, and a window
// that restarts after a reset can only delay a reset, never multiply one.
type APIOutageTracker struct {
	// Check performs the bounded live evaluation.
	Check func(context.Context) APICheckResult
	// GracePeriod is totalOutageGracePeriod: how long the combined outage
	// must persist before a reset may be committed.
	GracePeriod time.Duration
	// Interval is the evaluation cadence; a gap of at least two intervals
	// means the storage evaluation recovered and the accumulated window
	// resets.
	Interval time.Duration
	// Now is the clock.
	Now func() time.Time
	// Report runs on every classification change, never per evaluation, so
	// a sustained outage costs one notification, not one per tick. The
	// empty state (reached, identity intact) reports the recovery of a
	// previously reported state.
	Report func(APICheckResult)
	Log    logr.Logger

	mu               sync.Mutex
	lastEvaluation   time.Time
	unavailableSince time.Time
	combinedSince    time.Time
	reportedState    string
	reported         bool
}

// Outage runs one evaluation and reports the decision-table inputs: whether
// the API is currently unreachable, and whether the combined outage window
// has persisted through the configured grace period.
func (t *APIOutageTracker) Outage(ctx context.Context) (apiUnavailable, combinedOutage bool) {
	if t.Check == nil {
		// No check is never outage evidence: a reset needs a positive
		// unreachable classification.
		return false, false
	}
	now := time.Now
	if t.Now != nil {
		now = t.Now
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.lastEvaluation.IsZero() && now().Sub(t.lastEvaluation) > 2*t.Interval {
		// The storage evaluation recovered between calls (the provider runs
		// only while storage is unhealthy): the accumulated window never
		// leaks into the next outage period.
		t.unavailableSince, t.combinedSince = time.Time{}, time.Time{}
	}
	t.lastEvaluation = now()

	res := t.Check(ctx)
	switch res.Reachability {
	case APIUnreachable:
		if t.unavailableSince.IsZero() {
			t.unavailableSince = now()
		}
		if t.combinedSince.IsZero() {
			t.combinedSince = now()
		}
	default:
		// Reached or degraded: reset the unavailability interval. The
		// identity verdict never counts as outage evidence either.
		t.unavailableSince, t.combinedSince = time.Time{}, time.Time{}
	}
	t.reportChange(res)

	apiUnavailable = !t.unavailableSince.IsZero()
	combinedOutage = apiUnavailable && now().Sub(t.combinedSince) >= t.GracePeriod
	return apiUnavailable, combinedOutage
}

// stateOf compresses a result to its reportable state.
func (t *APIOutageTracker) stateOf(res APICheckResult) string {
	switch {
	case res.Reachability == APIUnreachable:
		return "Unreachable"
	case res.Reachability == APIDegraded:
		return "Degraded"
	case res.IdentityMismatch:
		return "IdentityMismatch"
	default:
		return ""
	}
}

func (t *APIOutageTracker) reportChange(res APICheckResult) {
	state := t.stateOf(res)
	if t.reported && state == t.reportedState {
		return
	}
	t.reported, t.reportedState = true, state
	if t.Report != nil {
		t.Report(res)
	}
}
