# Operator serving TLS security profiles

The operator's secure metrics and admission webhook endpoints follow the cluster
TLS security profile in `apiservers.config.openshift.io/cluster` when the
cluster asks components to honor it.

## Which settings apply

| `spec.tlsAdherence` | Endpoint TLS settings |
|---|---|
| `StrictAllComponents` | Cluster `spec.tlsSecurityProfile` |
| Unset (`NoOpinion`) or `LegacyAdheringComponentsOnly` | Intermediate default; one startup info message names the adherence mode |
| Any other (future) value | Cluster profile, for forward compatibility; logged at info level |

An honored Intermediate, Old, Modern or Custom profile is applied as
configured, with no additional weak-profile filtering. An honored Modern
profile therefore requires TLS 1.3.

The default is the Intermediate profile, with TLS 1.2 as the minimum version.
It is also used when:

- the cluster is not OpenShift, or platform detection is disabled;
- the `APIServer` config API is not served;
- the profile is unset, unknown, or `Custom` without a custom body;
- the initial read of the `APIServer` singleton fails. The operator logs the
  failure with a short reason only (for example `forbidden` or `timeout`) and
  keeps watching. When the watch first delivers the singleton, the operator
  restarts once unless adherence is `StrictAllComponents` (or an unknown value)
  with no profile set. With unset or `LegacyAdheringComponentsOnly` adherence,
  that restart happens even though the default settings do not change.

The minimum TLS version and TLS 1.2 cipher suites are converted with library-go
helpers. Groups use the operator's own mapping, which supports X25519,
secp256r1, secp384r1, secp521r1 and X25519MLKEM768. Unsupported cipher and
group entries are skipped.
If no group maps, Go's default groups apply; if no cipher maps,
library-go's default ciphers apply. Runtime and FIPS restrictions still apply,
so a mapped group or cipher is not guaranteed to negotiate. Go selects TLS 1.3
cipher suites itself. An invalid minimum TLS version is a startup error.

## Discovery and permissions

On OpenShift, the operator first checks, with a ten-second bound, whether
`config.openshift.io/v1` serves the `APIServer` resource. If it is absent,
the operator uses the default and does not watch. Other discovery errors,
such as denied access, API failures or timeouts, stop the operator from starting.

The request relies on the default Kubernetes `system:discovery` access to
`/apis/*`. The operator's RBAC adds `get`, `list` and `watch` on `apiservers`.
Clusters that restrict default discovery access must allow this request.

## Changes restart the operator container

Every operator replica watches the `APIServer` singleton, independent of
leader election. A replica restarts when a change affects whether the cluster
profile is honored, or changes the profile while it is honored. Group-only
changes count. Status changes, and profile changes while the profile is
ignored, do not. An equivalent but differently written profile (for example,
unset versus explicit Intermediate, or reordered lists) may still trigger a
restart.

To restart, the operator process exits and the Deployment's `Always` restart
policy restarts the container in the same Pod; the Pod is not necessarily
replaced. The new process reads the current policy at startup. Replicas can
restart at the same time, so admission, metrics and reconciliation can be
briefly unavailable, especially with one replica. Running ExternalDNS operands
are not restarted. An invalid honored profile can make the restarted
operator fail to start until the profile is corrected.

When the operator watches the singleton, `/readyz` includes a `tls-profile`
check that passes after the watch delivers its initial events. It does not
monitor the watch afterwards.

## HTTP/2 and TLS 1.2 ciphers

The webhook advertises HTTP/2 by default. An honored profile can allow TLS 1.2
ciphers that HTTP/2 forbids, such as the CBC suites in the Old profile or in a
Custom profile. If a client negotiates one of them, the TLS handshake succeeds
with `h2`, but Go then rejects the HTTP/2 connection with
`INADEQUATE_SECURITY`. TLS 1.3 is not affected. The operator does not add
ciphers or disable HTTP/2 on its own; use `--webhook-disable-http2` to serve
the webhook over HTTP/1.1. The metrics endpoint already uses HTTP/1.1.
