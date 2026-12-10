package blockpernode

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/medik8s/storage-based-remediation/v5/api/v1alpha1"
)

// apiCheckTimeout bounds each live reachability and identity request
// (design §5.5: "an authenticated API request with a time limit").
const apiCheckTimeout = 10 * time.Second

// APIReachability is the classification of one live API check
// (design §5.5). Any API-server response means reached:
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

// APIProbeOutcome is the evidence of one raw reachability request: whether
// the API server produced an HTTP response at all, and the transport error
// when it did not. The FIRST response is the evidence - a probe never
// retries, so a client-retry ladder cannot turn an answered 429 into a
// deadline error.
type APIProbeOutcome struct {
	// Responded reports whether an HTTP response arrived.
	Responded bool
	// StatusCode is the first response's status code when Responded is true.
	StatusCode int
	// Err is the transport-level error when Responded is false.
	Err error
}

// APIProbe issues one bounded reachability request against a known resource
// path and reports the first response.
type APIProbe func(context.Context) APIProbeOutcome

// NewHTTPProbe builds the reachability request: one bounded, authenticated
// GET against a known resource path, with no retry ladder and no resource
// discovery. The FIRST HTTP response is the evidence and the transport
// deadline is enforced on the http layer. The typed client is unsuitable
// here: client-go retries 429 and 5xx internally and can surface the final
// context deadline as a transport error, and its first use can pay resource
// discovery that eats the deadline - both would misreport a responding API
// as unreachable, and API-unavailable is reset-authorizing evidence.
func NewHTTPProbe(cfg *rest.Config, namespace string) (APIProbe, error) {
	if cfg == nil || cfg.Host == "" {
		return nil, fmt.Errorf("no API host configured")
	}
	transport, err := rest.TransportFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("build the API transport: %w", err)
	}
	probeClient := &http.Client{Transport: transport, Timeout: apiCheckTimeout}
	url := strings.TrimSuffix(cfg.Host, "/") +
		"/apis/" + v1alpha1.GroupVersion.Group + "/" + v1alpha1.GroupVersion.Version +
		"/namespaces/" + namespace + "/storagebasedremediations?limit=1"
	return func(ctx context.Context) APIProbeOutcome {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return APIProbeOutcome{Err: err}
		}
		if cfg.BearerToken != "" {
			req.Header.Set("Authorization", "Bearer "+cfg.BearerToken)
		}
		resp, err := probeClient.Do(req)
		if err != nil {
			return APIProbeOutcome{Err: err}
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		_ = resp.Body.Close()
		return APIProbeOutcome{Responded: true, StatusCode: resp.StatusCode}
	}, nil
}

// classifyProbeOutcome applies the classification table to one raw probe
// outcome: an HTTP response proves the transport path (authorization
// failures degrade; every other response - success, empty, NotFound, 429,
// 5xx - is a reached API, because a reset cannot be authorized on an
// answered request); only transport-level failures are unavailability.
func classifyProbeOutcome(outcome APIProbeOutcome) (APIReachability, string) {
	if !outcome.Responded {
		return classifyRequestError(outcome.Err)
	}
	switch outcome.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return APIDegraded, fmt.Sprintf("authorization failure: HTTP %d", outcome.StatusCode)
	}
	return APIReached, fmt.Sprintf("the API responded: HTTP %d", outcome.StatusCode)
}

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

// LiveAPICheck performs the bounded, authenticated API evaluation: the raw
// probe answers reachability from the first response, and when the API
// answered at all the identity request reads the own Node by name and
// compares its UID with the baseline recorded at enrollment, so a
// replacement Node that reuses the name is caught instead of trusted.
func LiveAPICheck(
	ctx context.Context,
	probe APIProbe,
	c client.Client,
	nodeName, baselineNodeUID string,
	log logr.Logger,
) APICheckResult {
	res := APICheckResult{}
	res.Reachability, res.Detail = classifyProbeOutcome(probe(ctx))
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
// the reachability decision table:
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
	// in the same *url.Error the transport failures use. The crypto/x509
	// types match in BOTH value and pointer form - the TLS handshake
	// returns some of them as values, and a value-form certificate error
	// must never fall through to the net.Error branch and count as outage
	// evidence. Invalid certificates share the same row
	// (x509.CertificateInvalidError, including expiry), and the TLS layer
	// wraps x509 errors in *tls.CertificateVerificationError.
	var certAuthorityPtr *x509.UnknownAuthorityError
	var certAuthority x509.UnknownAuthorityError
	var certHostnamePtr *x509.HostnameError
	var certHostname x509.HostnameError
	var certInvalidPtr *x509.CertificateInvalidError
	var certInvalid x509.CertificateInvalidError
	var constraintPtr *x509.ConstraintViolationError
	var constraint x509.ConstraintViolationError
	var tlsVerify *tls.CertificateVerificationError
	if errors.As(err, &certAuthorityPtr) || errors.As(err, &certAuthority) ||
		errors.As(err, &certHostnamePtr) || errors.As(err, &certHostname) ||
		errors.As(err, &certInvalidPtr) || errors.As(err, &certInvalid) ||
		errors.As(err, &constraintPtr) || errors.As(err, &constraint) ||
		errors.As(err, &tlsVerify) {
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
// inputs of the reset decision table. It is the combined-outage state
// machine: every evaluation arrives with the loop's CURRENT storage verdict,
// the API check runs only when that verdict is unhealthy (a healthy probe
// performs no reachability request at all - the storage failure is what
// starts the API-loss evaluation), and the combined-outage window opens when
// storage unhealthy and API unavailable are observed together and resets the
// moment either side recovers - explicitly, from the evaluation's own
// inputs, never inferred from the spacing between calls.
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
	// Now is the clock.
	Now func() time.Time
	// Report runs on every classification change, never per evaluation, so
	// a sustained outage costs one notification, not one per tick. The
	// empty state (reached, identity intact) reports the recovery of a
	// previously reported state.
	Report func(APICheckResult)
	Log    logr.Logger

	mu               sync.Mutex
	unavailableSince time.Time
	combinedSince    time.Time
	reportedState    string
	reported         bool
}

// Outage runs one evaluation with the loop's current storage verdict and
// reports the decision-table inputs: whether the API is currently
// unreachable, and whether the combined outage window has persisted through
// the configured grace period. A healthy storage verdict performs no reacha-
// bility request at all and clears the accumulated window: the combined
// outage requires both sides at once, recovered explicitly by this
// evaluation's own input, not inferred from time.
func (t *APIOutageTracker) Outage(ctx context.Context, storageUnhealthy bool) (apiUnavailable, combinedOutage bool) {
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

	if !storageUnhealthy {
		// Healthy storage costs no API request (the agreed contract: the
		// storage failure is what starts the API-loss evaluation) and the
		// combined window cannot survive it - either side recovering
		// resets the outage.
		t.unavailableSince, t.combinedSince = time.Time{}, time.Time{}
		// Close a reported classification: the outage window ended, so the
		// next window reports its own state again.
		t.reportChange(APICheckResult{Reachability: APIReached})
		return false, false
	}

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
