# Control-plane placement mode

An operator-side placement mode for running the console as a HyperShift
control-plane component: the operand runs on the **management cluster** in the
HCP namespace, exposure is **platform-owned** (the CPO router dials the
Service's ClusterIP:8443 directly), and TLS is served by the bridge pod from
a **platform-provided certificate**. The operator reads CRs and cluster
config from the **guest cluster** through the config API
([dual-API mode](dual-api.md)).

The mode is operator-side configuration only: the flags live on the operator
Deployment, created by CPO on the management cluster, outside guest reach.
No new user-facing API field.

## Flags

```
--placement=control-plane        # default: cluster (omitted = today's behavior)
--config-kubeconfig=<path>       # required: the guest cluster API
--serving-cert-secret=<name>     # required: kubernetes.io/tls secret (tls.crt/tls.key) in the operand namespace
--console-url=<url>              # required: absolute https, no port, no path (only the hostname is used)
--downloads-url=<url>            # optional: same format rules
--operand-namespace=<name>       # or OPERAND_NAMESPACE env (downward API): the HCP namespace
```

Validation fails fast at startup: control-plane placement **requires**
`--config-kubeconfig` and asserts dual-API mode explicitly, requires
`--serving-cert-secret` and a well-formed `--console-url` (a port would be
silently dropped by the config builder and break the OAuth redirect match).
The serving-cert secret gets a live existence check at startup that **warns
but does not fail** — cert-manager may lag behind operator startup; the sync
loop then waits on the secret with a `ConsoleServingCertSecretGet` condition.
The URLs must carry DNS-resolvable hostnames (a malformed host such as
`https://a;b` fails validation rather than reaching exposure). Setting

| Routes | none managed (dual-mode gate); the CPO router owns exposure |
| Service | ClusterIP, port 8443 → 8443, never requests a service-CA-signed cert (removed via the `-`-suffix annotation key) |
| Bridge serving cert | the provided secret (cert-manager or a reused platform wildcard); rotation is hot-reload, no rollout |
| Bridge mode | off-cluster: in-namespace `kube-apiserver.<hcp-ns>.svc:6443` endpoint, public endpoint from config-API Infrastructure, thanos/alertmanager off-cluster URLs, bearer-token-file from the token-minter sidecar |
| External URLs | operator-side flags win over the guest CR fields (see guardrails) |
| Operand ServiceAccounts | none created; pods run on the namespace `default` SA with `automountServiceAccountToken: false` |
| Downloads | oauth-proxy TLS sidecar on :8443 → 127.0.0.1:8080 mounting the provided cert; download-server pinned to UID 1001 with 6Gi ephemeral-storage |
## Guardrails — the guest CR is clamped

The guest `Console` and `Ingress` CRs are user-facing configuration for a
management-side workload the guest admin does not own. In control-plane mode
the operator wraps the Console informer once and every controller reading the
CR observes a sanitized copy:

- `managementState` is reported **Managed** (Removed is acted on in ~11
  controllers; the HostedCluster spec is the lifecycle owner — HC deletion
  tears down the namespace),
- legacy `spec.route` is cleared,
- `spec.ingress.consoleURL` / `clientDownloadsURL` are replaced by the
  operator-side values — this is also how URL precedence works: the operator
  value is in the field before any consumer's route-based branch,
  guest value the operator cannot honor (wrong scheme, a non-DNS host, or a
  port where none is allowed) is replaced by the operator value and counted
  as a clamp. A guest `clientDownloadsURL` is cleared while no downloads
  TLS proxy is present (`OAUTH_PROXY_IMAGE` unset: nothing could terminate
- `spec.unsupportedConfigOverrides` is cleared (it merges last over the
  operator-built console-config and could rewrite `servingInfo`,
  `consoleBaseAddress` or the off-cluster endpoint settings),
- the managed `console-config` layer
  (`openshift-config-managed/console-config`) is ignored, and
- `Ingress` componentRoutes are stripped (no custom domains, no
  `console-redirect` Service, no extra redirect URIs or additional base
  addresses).

Clamps are surfaced as a `ConfigClamped` condition on the guest Console CR
plus an event on transitions only (the resync runs every minute). Both are
anchored to the config (guest) cluster — the event lands next to the guest
Console CR in the guest's `openshift-console-operator` namespace, where the
guest admin looks.

namespace (a CPO deliverable, rendered per hosted cluster). A missing
ConfigMap yields the defaults. `podLabels` merge onto the pod template; the
    # replicas: 1                       # default 1; the safe default until
    #                                   # upstream session resilience lands
    #                                   # (multi-replica OIDC needs it, or
    #                                   # router session affinity)
    # konnectivitySidecar:
    #   image: <cpo-image>              # omit the sidecar entirely when unset
continuously reconciled. The token-minter creates the guest `console`
keeps the in-namespace guest KAS dial direct.
  the router's name-sorted ACL evaluation.
- **the platform base domain**: custom hostnames must sit OUTSIDE the
  platform's base domain entirely. The operator derives the domain from the
  Infrastructure `apiServerURL` (the `-k8s-public-endpoint` source) by
  dropping the host's first label — `api.<cluster>.<domain>` →
  `<cluster>.<domain>`, the per-cluster territory the control-plane router
  serves its SNI names under — and clamps a `consoleURL` or
  `clientDownloadsURL` override equal to or under it to the platform
  value, counted on `ConfigClamped`. Under the domain, a guest Route could
  shadow platform names at deeper labels, and platform wildcard
  certificates could cover the guest host (the coalescing hazard below).
  This replaces any exact-API-hostname special case: the whole domain is
  off limits, not just the reserved first labels (which stay guarded
  route-side as the SNI-shadowing backstop).
**Host/certificate update ordering — never host-first.** A Route may not
claim a NEW custom host until the deployment rollout that mounts its
covering certificate has completed. The placement route controller holds
the platform host while the rollout is in progress and flips the Route
host once the deployment's live template mounts the effective certificate
and no ready pod runs a template that does not (ReplicaSet-level
attribution — the deployment's status counters cannot tell which pods
are ready). An already-claimed custom host is kept through later rollouts
(hysteresis), and a reversion to the platform host is never delayed.
the custom hostname with the reserved-platform-label guard and the
cert-bearing-rollout gate intact; only the certificate source changes.
## Deliverables split

Operator (this mode):

- off-cluster bridge config and flags, sidecars, volumes, scheduling,
  ClusterIP service shape, TLS mount, guardrails, URL precedence.
  hostname+certificate switching, carry-time SAN validation, the
  Degraded-only overlap detection, the platform-domain rule, the
  cert-bearing-rollout Route gate, and the TLS-passthrough console and
  downloads Routes.

CPO / deployer (outside this repo):

- the operator Deployment with the flags and env (`CONSOLE_IMAGE`,
  `DOWNLOADS_IMAGE`, `OAUTH_PROXY_IMAGE` for the downloads TLS sidecar),
  the guest kubeconfig injection, the serving-cert secret (cert-manager
  `Certificate` or a reused platform wildcard; `kubernetes.io/tls` with
  `tls.crt`/`tls.key`), the `root-ca` / `service-serving-ca` ConfigMaps,
  the `console-scheduling` template, the router Routes and the
  router → console:8443 NetworkPolicy, management-side RBAC (the
  `examples/dual-api/` Role applied in the HCP namespace), and the
  guest-side OIDC client secret (see below).
- **OIDC client secret carry is out of scope** (a later PR). The
  `oauthclientsecret` controller copies the secret referenced by the
  Authentication CR's OIDC client config from the guest `openshift-config`
  namespace into the operand `console-oauth-config` secret, which works in
  dual mode — test with a manually applied secret, as the experiment did.
- Custom domains stay clamped until a guest→management certificate carry
  exists.
- Requires a bridge image with the off-cluster `-service-ca-file` trust
  and proxy management fixes (merged upstream via
  openshift/console#17185, 2026-11-04) — any current build from upstream
  main carries them.
- **Multi-replica OIDC sessions are not solved upstream**: the
  refresh-token approach (openshift/console#17420) is an open draft and
  its approach is not settled. Until a correct implementation merges,
  `replicas: 1` is the safe default (the operator's default); running
  more replicas without router session affinity forces re-logins when
  requests land on a replica without the session.
