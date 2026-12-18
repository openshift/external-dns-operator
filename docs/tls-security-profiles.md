# Operator serving TLS security profiles

The operator retains controller-runtime for its metrics, webhook and controller
servers. When platform detection sets `Config.IsOpenShift` to true, startup first
discovers whether `config.openshift.io/v1` serves the `APIServer` resource. Both
secure metrics and admission webhook listeners use the cluster
`APIServer` configuration (`apiservers.config.openshift.io/cluster`) when
`spec.tlsAdherence` is `StrictAllComponents`. Unknown adherence values also honor
the profile for forward compatibility and produce a warning log. Unset adherence
and `LegacyAdheringComponentsOnly` use the shared Intermediate default (TLS 1.2 minimum)
and emit one startup info message with the known adherence mode and fallback.
The same default applies on non-OpenShift clusters and when platform detection
is disabled; these cases skip TLS discovery, the centralized singleton read and observer.
Explicitly honored Intermediate, Old, Modern and Custom profiles retain their
configured settings; there is no additional weak-profile filtering.
The Intermediate fallback allows compatible TLS 1.2 clients; an explicitly
honored Modern profile still requires TLS 1.3.

Discovery uses the authenticated operator REST configuration and a targeted,
bounded request. An absent group/version or APIServer resource selects the
fallback without reading the singleton or registering a watch. Other discovery
errors, including denied access, API failures and timeouts, fail startup with a
bounded diagnostic. This differs from singleton GET failures after successful
discovery, which retain the default/log/watch recovery described below.
The default Kubernetes `system:discovery` role grants authenticated identities
GET access to `/apis/*`; the operator's resource RBAC grants APIServer
get/list/watch separately. No broad discovery grant is added. Clusters that
restrict default discovery access must permit this request or startup fails.

Named profiles and Custom minimum TLS version, TLS 1.2 ciphers, and groups are
converted using library-go crypto helpers and a bounded Go group mapping:
X25519, secp256r1, secp384r1, secp521r1, and X25519MLKEM768. Runtime and FIPS
constraints still apply; mapping a group does not guarantee it can negotiate.
TLS 1.3 cipher suites are selected by Go, not the TLS 1.2 cipher list.

The webhook advertises HTTP/2 by default. An explicitly honored Custom profile
can allow a TLS 1.2 cipher that HTTP/2 forbids: for example, CBC-only TLS 1.2
can complete the TLS handshake with `h2` selected, but Go then rejects the
HTTP/2 connection with `INADEQUATE_SECURITY`. TLS 1.3 is unaffected by that
TLS 1.2 cipher list. Clients using HTTP/2 over TLS 1.2 need compatible ciphers;
the operator does not add ciphers or automatically disable HTTP/2 to override
the honored profile. `--webhook-disable-http2` explicitly selects HTTP/1.1;
metrics already uses HTTP/1.1. Runtime/FIPS restrictions may reject a cipher
earlier during TLS negotiation, even for HTTP/1.1.

Unsupported entries are skipped; if no groups map, Go's default group selection
applies, and if no ciphers map, library-go supplies default ciphers. There is no
additional rejection of an all-unmapped list. Nil/unknown profiles and a Custom
profile without a Custom body use the shared Intermediate default. An invalid minimum
TLS version is a startup error. API schema validation may reject malformed
profiles before the operator sees them.

## Changes restart the operator container

Every serving replica watches the singleton independently of leader election.
A change restarts that replica if adherence changes whether the cluster profile
is honored, or if the raw profile changes while honored. Group-only changes
count. Unset-to-Legacy changes, status changes, and profile-only changes while
ignored do not restart it. Raw nil versus explicit Intermediate and list-order
changes may restart even when negotiated settings would be equivalent.

The observer cancels the manager context. Controllers and listeners stop,
`Start` returns, and the process exits normally. The Deployment-managed Pod's
`Always` restart policy restarts the container; the Pod UID need not change.
The new process reads the latest policy and creates new listeners. There is no
in-process reload or previous-process policy persistence. Certificate loading
and rotation, metrics authentication/authorization, webhook HTTP/2 configuration,
and metrics HTTP/1.1 restriction retain their existing controller-runtime paths.

Replicas can restart concurrently; Deployment rolling-update budgets do not
serialize self-exits. Admission, metrics, and reconciliation can be unavailable
during restart, especially with a single replica. Existing ExternalDNS operand
processes do not need a policy-triggered restart.

## Platform gating and read failures

The existing platform detection result gates centralized TLS handling. With
`Config.IsOpenShift` false, no TLS discovery/client or observer is created.
With it true, targeted APIServer resource discovery runs first. Discovery errors
other than authoritative absence abort startup; absence skips the read/watch.
When the API is served, an initial singleton GET failure (including NotFound,
Forbidden or timeout) selects Intermediate
and still registers the observer. The diagnostic contains only a fixed message
and a bounded reason classification, not the raw error. TLS client construction
errors still abort startup. Discovery and the initial GET each have a ten-second
bound and honor cancellation. After the targeted discovery, the singleton client
uses an explicit APIServer REST mapping without redundant discovery. The manager
and shared cache still use their normal discovery independently.

The failed-GET comparison baseline is nil profile plus Strict adherence. A later
successful cache observation can detect a difference and restart the container to
recover the desired policy. Strict plus a nil desired profile needs no restart;
Legacy or Strict plus a nonnil desired profile does. A shared-cache informer
handles Add and Update events against the startup baseline on every replica,
without a redundant GET or leader-election dependency. Cache list/watch errors
follow informer retry/reconnect behavior, not a separate reconcile read path.
Initial list events close the startup-read/watch gap. Watch bookmarks are
enabled by the pinned controller-runtime defaults, so WatchList
initial-events-end can complete cache synchronization.

When watching is enabled, `/readyz` includes a nonblocking TLS-profile check
alongside the existing webhook check. It uses the actual event handler
registration's `HasSynced`, not merely the informer store's sync status, and
waits for initial delivery to that handler. Registration itself does not wait
for cache startup. Disabled or absent-API observers add no TLS readiness gate;
liveness is unchanged. An initially empty list can sync without a singleton.
This is not an ongoing watch-health check or proof that policy was applied.
The callback's scoped panic recovery may return after an incomplete event,
allowing delivery to count as synced; it logs a fixed diagnostic without panic
payloads and does not guarantee a retry or add a restart-on-panic policy.

Default serving during initial-read recovery may temporarily differ from desired
Strict restrictions. Errors that prevent initial handler synchronization keep
TLS readiness false. Watch failures after initial sync are not monitored by
this check and can prevent convergence. An invalid honored policy can cause a restart followed by startup
failure until the desired configuration is corrected.

## Validation contract

Acceptance testing measures up to 300 seconds from a persisted policy change to
all serving replicas restarting, becoming ready and enforcing both endpoint
policies. No-restart cases have a 60-second observation plus deterministic
comparator tests. These are validation bounds, not availability guarantees.
Fault recovery is measured separately from fault clearance; persistent faults
cannot guarantee convergence. Fresh-process handshake/session tests must not
confuse shutdown/refusal with rejection of a prohibited TLS offer.

Local tests use isolated API/watch and TLS fixtures; they do not modify a live
cluster. Live acceptance additionally requires separately authorized access to
a cluster with the Groups and TLSAdherence schemas/gates and capable PQC/FIPS
clients. Missing capabilities must be recorded as deferred, not passed.
