# Control-plane placement mode

An operator-side placement mode for running the console as a HyperShift
control-plane component: the operand runs on the **management cluster** in the
HCP namespace, exposure is **platform-owned** (the CPO router dials the
Service's ClusterIP:8443 directly, or — see "Route exposure in placement
mode" — an operator-managed Route on platforms that expose control-plane
components that way), and TLS is served by the bridge pod from a
**platform-provided certificate**. The operator reads CRs and cluster
config from the **guest cluster** through the config API
([dual-API mode](dual-api.md)).

The mode is operator-side configuration only: the flags live on the operator
Deployment, created by CPO on the management cluster, outside guest reach.
No new user-facing API field.

## Flags

```
--placement=control-plane        # default: cluster (omitted = today's behavior)
--config-kubeconfig=<path>       # required: the guest cluster API
--serving-cert-secret=<name>     # required: kubernetes.io/tls secret (tls.crt/tls.key) in the operand namespace, covering only the console hostname
--downloads-serving-cert-secret=<name>  # optional: the downloads TLS sidecar's own kubernetes.io/tls secret, covering only the downloads hostname;
                                  # empty derives console-downloads-serving-cert
--console-url=<url>              # required: absolute https, no path; an explicit port is allowed and preserved
--downloads-url=<url>            # optional: absolute https, no port, no path
--operand-namespace=<name>       # or OPERAND_NAMESPACE env (downward API): the HCP namespace
```

The flags carry the **platform defaults**; the user can override the
console and downloads URLs through the standard console config on the
guest cluster (`spec.ingress.consoleURL` / `spec.ingress.clientDownloadsURL`
on the Console CR). Precedence: user override (non-empty, config side) >
platform flag > derived default. The operator arbitrates and emits the
effective values everywhere — Routes, bridge config, the CLI-downloads CR,
the clamps.

Validation fails fast at startup: control-plane placement **requires**
`--config-kubeconfig` and asserts dual-API mode explicitly, requires
`--serving-cert-secret` and a well-formed `--console-url` (absolute https,
no path, query or fragment). The console URL may carry an explicit port,
which is **preserved** into the console-config's `consoleBaseAddress` — the
bridge derives its OAuth redirect URI from that address, so a console
served on a non-443 port (for example behind a port-forward) must carry
the port to match the registered redirect URI. The downloads URL keeps
the port-less shape.
The URLs must carry DNS-resolvable hostnames (a malformed host such as
`https://a;b` fails validation rather than reaching exposure). Setting
`--downloads-url` without `OAUTH_PROXY_IMAGE` also fails: the downloads URL
is https and only the oauth-proxy TLS sidecar terminates it.
`--downloads-serving-cert-secret` is placement-gated the same way and is
otherwise optional; empty derives `console-downloads-serving-cert`. The
serving-cert secrets get a live existence check at startup that **warns
but does not fail** — cert-manager may lag behind operator startup; the
console sync loop then waits on the secret with a
`ConsoleServingCertSecretGet` condition, and the downloads pod waits in
ContainerCreating until its secret lands. Earlier versions required the
console certificate's SAN to also cover the downloads hostname; that
requirement is superseded — each certificate covers exactly its own
hostname now (see the Downloads row below).

## What changes in control-plane mode

| Aspect | Behavior |
|---|---|
| Routes | upstream's two-route model, split by owner: the DEFAULT `console`/`downloads` Routes are **platform-owned** (CPO: platform hostnames, targeting the operator's Services); the operator manages ONLY the custom Routes (`console-custom`/`downloads-custom` as rendered by CPO), created while a custom hostname is active and deleted on reversion (see below) |
| Service | ClusterIP, port 8443 → 8443 (downloads: 8443 with the oauth-proxy sidecar, 8080 without it — the Service always targets the port that is actually listening), never requests a service-CA-signed cert (removed via the `-`-suffix annotation key) |
| `service-ca` ConfigMap | not created, no injection requested; the HCP-namespace guest bundles are mounted instead |
| Bridge serving cert | the provided secret (cert-manager or a reused platform wildcard); rotation is hot-reload, no rollout. A carried guest certificate takes precedence for a custom hostname (see below) |
| Bridge client trust | guest KAS CA (ConfigMap `root-ca`, key `ca.crt`) via `-ca-file`; guest service-serving CA (ConfigMap `service-serving-ca`, key `service-ca.crt`) via `-service-ca-file` |
| Bridge mode | off-cluster: guest kube-apiserver endpoint from the scheduling template (default: the in-namespace `kube-apiserver.<hcp-ns>.svc:6443` service), public endpoint from config-API Infrastructure, thanos/alertmanager off-cluster URLs, bearer-token-file from the token-minter sidecar |
| External URLs | a non-empty guest CR value (the user override) wins over the operator-side flags; values the operator cannot honor are clamped and surfaced (see guardrails) |
| Operand scheduling | operator-side template (see below), not guest-Infrastructure-derived |
| Operand ServiceAccounts | none created; pods run on the namespace `default` SA. The bridge pod sets `automountServiceAccountToken: false`; the downloads pod automounts its token only when the oauth-proxy TLS sidecar is present (the proxy builds a Kubernetes client at startup and the in-cluster token is its only client source; auth is bypassed for every path, so the token enables client construction only) |
| Downloads | oauth-proxy TLS sidecar on :8443 → 127.0.0.1:8080 mounting its **own** serving-cert secret (`--downloads-serving-cert-secret`, default `console-downloads-serving-cert`; the console secret stays on the bridge); download-server pinned to UID 1001 with 6Gi ephemeral-storage. Setting `--downloads-url` without `OAUTH_PROXY_IMAGE` fails at startup (nothing else can terminate the https URL). Each certificate covers exactly its own hostname: both endpoints can share one router LB IP behind SNI-routed TLS passthrough, and browsers HTTP/2-coalesce same-IP connections — a certificate validating both origins lets a downloads request ride the console connection and land on the bridge's auth flow (missing_state). The sidecar runs `-provider=openshift` with `-skip-auth-regex=^/` (a pure TLS terminator): openshift is the only provider value the proxy recognizes, and its `Complete()` unconditionally starts a ConfigMap informer on `openshift-config-managed/oauth-serving-cert` — on a non-OpenShift management cluster that informer has no RBAC and its reflector logs a forbidden error roughly every 45s. Accepted deliberately: no provider-less mode exists in the proxy source, and the RBAC alternative would have the operator create a foreign namespace and role on the management cluster (platform territory; the namespace does not even exist on GKE-style hosts). The spam is log noise only — TLS termination is unaffected |
| Owner references | none (dual-mode gate) |

## Guardrails — the guest CR is clamped

The guest `Console` and `Ingress` CRs are user-facing configuration for a
management-side workload the guest admin does not own. In control-plane mode
the operator wraps the Console informer once and every controller reading the
CR observes a sanitized copy:

- `managementState` is reported **Managed** (Removed is acted on in ~11
  controllers; the HostedCluster spec is the lifecycle owner — HC deletion
  tears down the namespace),
- legacy `spec.route.hostname` is cleared (the host derives from the
  effective console URL); `spec.route.secret` is **kept** — it names the
  guest custom-certificate carry source (see "Custom hostname and
  certificate" below),
- `spec.ingress.consoleURL` / `clientDownloadsURL` carry the **effective**
  values: a non-empty guest value (the user override) wins, the operator
  flags supply the platform defaults when the guest fields are empty, and a
  guest value the operator cannot honor (wrong scheme, a non-DNS host, a
  port where none is allowed, or a reserved platform first label — an SNI
  name the platform router serves, see the route section below) is
  replaced by the operator value and counted
  as a clamp. A guest `clientDownloadsURL` is cleared while no downloads
  TLS proxy is present (`OAUTH_PROXY_IMAGE` unset: nothing could terminate
  the https URL), and a custom hostname whose covering guest certificate
  is not available is withheld to the platform hostname (see "Custom
  hostname and certificate"),
- `spec.unsupportedConfigOverrides` is cleared (it merges last over the
  operator-built console-config and could rewrite `servingInfo`,
  `consoleBaseAddress` or the off-cluster endpoint settings),
- the managed `console-config` layer
  (`openshift-config-managed/console-config`) is ignored, and
- `Ingress` componentRoutes are stripped (no custom domains, no
  `console-redirect` Service, no extra redirect URIs or additional base
  addresses), and
- the guest-config copies land under **fixed operand names** (see
  below): a guest-chosen ConfigMap or secret name is never an object name
  in the HCP namespace.

**The guest-config copies** (the custom-logo ConfigMaps, the OIDC provider
CA ConfigMap, and the custom-certificate carries) never take a
guest-chosen name in the operand namespace:

- the custom-logo copies land under fixed per-slot names:
  `console-custom-logo-masthead` / `console-custom-logo-favicon` (the
  deprecated `customLogoFile` is the masthead slot), each suffixed
  `-dark` / `-light` when the two theme modes of a type reference
  different ConfigMaps (each mode's source needs its own copy). The
  operand keeps mounting them under the guest-chosen volume names and
  paths (`/var/logo/<name>/`: the console-config references the guest
  names); only the ConfigMap each volume is backed by switches to the
  fixed copy name;
- the OIDC provider CA copy lands under
  `console-oidc-provider-ca` (`ProviderCACopyName`);
- the custom-certificate carries land under
  `console-custom-serving-cert` / `downloads-custom-serving-cert` (and
  their staged mirrors; see "Custom hostname and certificate").

All these destination names are fixed by construction (see
`LogoCopyDestinations`, `ProviderCACopyName` and customcert.go): a
guest-chosen name is never an object name in the HCP namespace. The
logo and CA copies are plain
upstream applies (created, updated, deleted with the reference — cluster
mode keeps the upstream source-name destinations unchanged).

**The managed-copy mark** covers the certificate carries only (fixed
names, placement-only machinery): every carry and its staged mirror is
a plain apply — created or updated, always carrying the
`console.operator.openshift.io/managed-copy=true` annotation — and a
cleared reference deletes its carry only when the mark is present. The
annotation is a cross-repo contract: CPO's opt-out cleanup deletes the
carry Secret names only when it is present.

Clamps are surfaced as a `ConfigClamped` condition on the guest Console CR
plus an event on transitions only (the resync runs every minute). Both are
anchored to the config (guest) cluster — the event lands next to the guest
Console CR in the guest's `openshift-console-operator` namespace, where the
guest admin looks.

## Scheduling and sidecar template

Replicas, affinity, strategy, node selector and tolerations are derived from
the **guest** Infrastructure CR in cluster mode; they are meaningless for a
management-cluster workload. In control-plane mode the operator instead
applies a template ConfigMap, `console-scheduling`, in the operand (HCP)
namespace (a CPO deliverable, rendered per hosted cluster). The
`konnectivitySidecar` entry is **mandatory**: without the socks5 tunnel the
bridge's plugin/thanos/alertmanager proxy URLs resolve in the management
cluster's DNS — an SSRF-shaped hole into the management cluster's services —
so a missing template, or one without the sidecar, degrades the deployment
sync (`FailedGetSchedulingConfig` on the console operator,
`DownloadsDeploymentSync` on the downloads controller) until CPO provides
it. `podLabels` merge onto the pod template; the
`hypershift.openshift.io/request-serving-component: "true"` label is always
applied (the CPO router's egress NetworkPolicy only reaches pods carrying
it) and cannot be overridden.

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: console-scheduling
  namespace: <hcp-namespace>
data:
  scheduling: |
    # replicas: 1                       # default 1 (an explicit 0 is coerced
    #                                   # to 1 — teardown belongs to the
    #                                   # HostedCluster lifecycle); the safe
    #                                   # default until upstream session
    #                                   # resilience lands (multi-replica
    #                                   # OIDC needs it, or router session
    #                                   # affinity)
    # priorityClassName: hypershift-control-plane   # default
    # nodeSelector: {}
    # tolerations: []
    # podLabels: {}
    # kubeAPIServerEndpoint: kube-apiserver.<hcp-namespace>.svc:6443   # default shown
    konnectivitySidecar:               # MANDATORY (see above)
      image: <cpo-image>
      # command: /usr/bin/control-plane-operator konnectivity-socks5-proxy run --prefer-ipv4=true   # default shown
    #   kubeconfigSecret: service-network-admin-kubeconfig   # defaults shown
    #   proxyCertSecret: konnectivity-client
    #   proxyCAConfigMap: konnectivity-ca-bundle
    # tokenMinterSidecar:
    #   image: <cpo-image>
    #   audience: <hcp-issuer-url>      # guest KAS accepts SA tokens with this audience
    #   serviceAccountNamespace: openshift-console   # identity, pinned
    #   serviceAccountName: console
    #   kubeconfigSecret: service-network-admin-kubeconfig
```

The operator emits the konnectivity-socks5 and token-minter sidecars itself
(framework shapes, parameterized): CPO's framework injection applies to
Deployments CPO creates, and the bridge Deployment is operator-owned and
continuously reconciled. Two template fields exist for the pieces the
hypershift wiring (and a standalone placement deployment) may need to
substitute: `konnectivitySidecar.command` (the sidecar's container command,
one whitespace-separated string; the default is the control-plane
operator's konnectivity-socks5-proxy invocation) and
`kubeAPIServerEndpoint` (the guest KAS endpoint the off-cluster bridge
dials; the default is the in-namespace HCP service, and `NO_PROXY` follows
its host so the KAS dial stays direct). The token-minter's `audience` is required (the
guest KAS only accepts service-account tokens whose audience is the cluster
issuer), and its `kubeconfigSecret` backs its own volume — shared with the
konnectivity sidecar's volume when both name the same secret. The token-minter creates the guest `console`
ServiceAccount if absent — the operator's operand-SA role does not cover the
guest identity namespace, which is why the minter (which holds a guest admin
kubeconfig) owns it. With the konnectivity sidecar present, the bridge
container gets `HTTP(S)_PROXY=socks5://127.0.0.1:8090` and a `NO_PROXY` that
keeps the in-namespace guest KAS dial, the OIDC issuer host, and the cloud-API
domain suffixes (a mirror of the sidecar's IsCloudAPI allowlist, covering the
token/JWKS endpoints learned from the discovery document) direct.

The issuer entry's **trust source is the scheduling template**, not the guest
Authentication CR: the template carries a top-level `oidcIssuerURL` (the full
issuer URL) that CPO renders from the HostedCluster configuration, and the
operator puts its host on `NO_PROXY`. The guest CR is a mirror a guest admin
can tamper with until HCCO reverts it — a tampered issuer host on `NO_PROXY`
is a direct dial into the management network. With no template issuer the
operator **fails closed**: no issuer entry, the issuer dial rides the tunnel
and login fails visibly (zero-worker guests have no konnectivity agents)
until the platform template carries the field.

## Route exposure in placement mode

Placement mode follows **upstream's two-route model**, with the ownership
split the platform needs:

- **the DEFAULT `console` and `downloads` Routes are platform-owned.** CPO
  creates and manages them — platform hostnames, targeting the operator's
  `console` and `downloads` Services, admission-side
  labels. The operator never creates, updates or deletes them and never
  writes or clears labels on them. No `console-redirect` exists anywhere
  in placement mode (the redirect machinery is cluster-mode-only; the
  platform hostname serves the console directly, and the operator
  tolerantly removes the name every sync).
- **the operator owns ONLY the custom Routes** — upstream's own shape:
  upstream names and manifests (`console-custom` / `downloads-custom`,
  built from the upstream `<name>-custom-route.yaml` assets), created
  while a custom hostname is active (the effective URL's host differing
  from the platform value), `spec.host` = the custom hostname, **DELETED
  on reversion** — upstream's create-when-set / delete-when-unset
  lifecycle (`RouteSyncController.SyncCustomRoute`).
- **upstream's default-route fold has no placement counterpart.** Upstream
  folds a custom secret onto the DEFAULT route when the custom hostname is
  empty or equals the default (`NewRouteConfig`); in placement the default
  Routes are CPO's passthrough Routes, so the fold's effect is the mount:
  a carried guest certificate covering the PLATFORM hostname is mounted
  on the bridge (or the downloads TLS sidecar) and served for that SNI.
  No route-TLS is ever written on the default routes.
- **reserved platform hosts**: a host whose FIRST label is a reserved
  platform label (`api`, `oauth`, `ignition`, `kas`, `kube-apiserver`,
  `konnectivity`, `metrics` — the control-plane SNI names the platform
  router serves as `<label>.<domain>`) never reaches a Route. The
  CR-level clamp retracts a guest override claiming such a host to the
  platform value, counted on `ConfigClamped` exactly like the
  platform-domain rule below — so `consoleBaseAddress`, the OAuthClient
  redirect URIs and the CLI download links never point at a host no
  Route will serve. The route-side guard stays as the backstop, and its
  `PlacementRouteHostClamped` event is config-anchored (it is a clamp
  notification about guest configuration). Without the guard a guest
  console-URL override of `https://oauth.<domain>` would
  put the console Route onto the guest OAuth SNI name and shadow the real
  OAuth backend in the router's name-sorted ACL evaluation.
- **the platform base domain**: custom hostnames must sit OUTSIDE the
  platform's base domain entirely. The operator derives the domain from the
  Infrastructure `apiServerURL` (the `-k8s-public-endpoint` source) by
  dropping the host's first label — `api.<cluster>.<domain>` →
  `<cluster>.<domain>` — and clamps a `consoleURL` or `clientDownloadsURL`
  override equal to or under it to the platform value, counted on
  `ConfigClamped`. Under the domain, a guest Route could shadow platform
  names at deeper labels, and platform wildcard certificates could cover
  the guest host (the coalescing hazard below). This replaces any
  exact-API-hostname special case: the whole domain is off limits, not
  just the reserved first labels (which the CR-level reserved-label rule
  retracts first, the route-side guard remaining as the
  SNI-shadowing backstop).

### The customRoutes contract (CPO-rendered)

The hypershift-specific shape of the custom Routes is **not the operator's
knowledge**: it is rendered by CPO into the `console-scheduling`
ConfigMap's `scheduling` key, as a `customRoutes` section — everything the
operator needs to create its Routes correctly, and nothing else:

```yaml
customRoutes:
  name: console-custom          # the console custom Route's name
  downloadsName: downloads-custom  # the downloads custom Route's name
  tlsTermination: passthrough   # the only supported policy (TLS ends at the operand)
  labels:                       # applied VERBATIM at creation
    hypershift.openshift.io/route-visibility: private     # external-dns exclusion
    hypershift.openshift.io/hosted-control-plane: <namespace>  # router admission (public mode)
```

- **names** — whitelisted in CPO's operand-route list; the config is the
  single source, the operator has no hardcoded fallback. The management
  Role's name-scoped route writes must follow the rendered names.
- **tlsTermination** — required; only `passthrough` is supported (TLS
  terminates at the operand from the carried certificate).
- **labels** — the complete hypershift label set, per-mode and
  CPO-computed: the router-ADMISSION labels plus the external-dns
  exclusion (`route-visibility: private` — the customer-owned hostname
  must not be DNS-managed). Applied verbatim through full label
  reconciliation: a Route is created **already-admittable** (no unlabeled
  window), and a re-rendered contract — an HCP mode transition — replaces
  the previous label set in full. CPO does not label the operator's
  custom Routes at all.
- **fail closed**: while a custom hostname is active but the section is
  absent or invalid, the controller creates no custom Route and degrades
  `PlacementRouteSync` with an explicit reason; the platform hostname
  keeps being served by CPO's default Routes, so the stuck state is safe.
  With no custom hostname active, an absent section is a no-op (leftover
  custom Routes cannot be cleaned without the rendered names and stay
  until the contract is rendered again).
- A **name change** in the render is a coordinated contract change (the
  whitelist changes with it): the Route under the previous name lingers
  until that coordination removes it — the operator cannot know names the
  config no longer renders. Treat the names as immutable in practice.

### Creation timing — never cert-first

A custom Route is created only after the deployment rollout mounting its
covering certificate has completed: the deployment's live template mounts
the effective certificate, the ReplicaSet matching that template has at
least one available (Ready) pod, and no ready pod runs a template that
does not mount it (ReplicaSet-level attribution — the deployment's status
counters cannot tell which pods are ready, and a gate that accepts zero
ready pods would publish the hostname onto traffic that reaches
nothing). Same-name material rotation is deliberately not gated: both TLS
terminators hot-reload the mounted serving-cert files (the bridge re-reads
the key pair on every handshake; the downloads oauth-proxy watches the
files through the dynamic-certificates machinery), so a renewal takes
effect without a rollout and needs none. A Route already carrying the
ACTIVE custom host is kept as-is (its certificate is live by
construction), so transient gate closures over pod churn do not unpublish
a working hostname; a Route carrying a RETRACTED host is deleted right
away — its deletion publishes nothing — and the reversion is never
delayed by any rollout state.

The operator never writes labels on Routes it does not own. Revert =
delete the custom Route; the labels leave with it. The controller runs
whenever placement mode is active, so a cleared hostname source is
reconciled, not ignored.

The cluster-mode route controller stays disabled in dual mode — its
hostnames and certificates derive from config-side Ingress and
IngressController objects, which would produce wrong routes on the
deployment cluster. Route management exists only under placement.

### Custom hostname and certificate

End-users have no management-cluster access, and no secret may transit the
managed platform: customer-owned certificates for custom hostnames cross
from the **guest** API, carried by the operator — the same channel as the
OAuth client secret, with zero platform involvement.

**Per-endpoint certificates.** Each endpoint carries its OWN certificate;
a single certificate covering both custom hostnames is the
HTTP/2-coalescing failure mode (a browser holding a console connection
rides a downloads request on it when one certificate validates both
origins, landing it on the bridge's auth flow) and is rejected:

- **Console**: the guest sets `spec.route.secret` — the cluster-mode
  custom-certificate convention, mirrored exactly: cluster mode reads
  the named secret from the guest's `openshift-config` namespace
  (route/controller.go, `GetCustomRouteTLSSecret`) — naming a
  `kubernetes.io/tls` secret (tls.crt/tls.key) there. Carried
  into the operand (HCP) namespace under the fixed name
  `console-custom-serving-cert`.
- **Downloads**: the guest creates a `kubernetes.io/tls` secret named
  `console-downloads-custom-cert` (fixed name) in the guest's
  `openshift-config` namespace — the standard OpenShift config
  namespace: cluster mode has no downloads secret field on the Console
  CR, and its standard mechanism (Ingress
  `spec.componentRoutes[downloads].servingCertKeyPairSecret`, which the
  route controller also resolves against `openshift-config`) uses a
  guest-chosen name, so no mandatory standard name exists to adopt.
  Carried under the fixed name `downloads-custom-serving-cert`. Both
  carries thus read from the one standard namespace, already granted to
  the config-API identity for the console carry.

Both carries land in **staged** operand copies first
(`console-custom-serving-cert-staged` /
`downloads-custom-serving-cert-staged`, both fixed, never
mounted); the operator validates the staged material and writes the
**effective** (mounted) secret only when admissible. All four names are
fixed (never guest-chosen), the
carries are fail-soft while a source is absent, and a cleared reference
or removed source deletes staged and effective copies alike.

**Carry-time SAN validation (pre-activation).** A staged certificate whose
SANs cover BOTH hostnames — the desired console host AND the desired
downloads host (guest override if set, platform value otherwise) — is
**rejected at carry**: it is never written into the effective (mounted)
secret, a previously admissible copy is withdrawn, and the rejection is
counted on `ConfigClamped`. The gate re-evaluates on every sync against
the desired pair, so a carry that becomes both-covering when an override
changes is withdrawn too — the untrusted guest path can never mount
material that would activate a coalescing overlap.

**Atomic hostname+certificate switching.** A custom hostname (the
`consoleURL` / `clientDownloadsURL` override) applies ONLY while its
covering certificate is available and valid: hostname and certificate
switch together per endpoint. When the certificate is missing (absent
reference, carry not landed yet) or its SANs do not cover the hostname,
the endpoint stays on the **platform hostname and platform certificate**
and a clamp reason + event fire — never the custom hostname with a
non-covering certificate (a guaranteed browser TLS error). The retraction
lives in the sanitizing Console informer wrapper, so every consumer —
Routes, console-config, CLI-downloads CR, deployments — observes the same
atomic state, and a landing certificate flips it back.

**Coalescing-hazard residual (documented, not detected).** The
admission-time checks — the Console CRD's CEL validation keeping the
two carry sources from naming the same secret, and the carry-time SAN
rejection of a certificate covering both resolved hostnames — keep
every overlap shape out except one: a guest certificate whose SANs
deliberately claim the other endpoint's PLATFORM hostname (there is no
accidental path: customer wildcards and multi-SAN certificates cover
their own domains, never the platform's) combined with a
post-promotion retraction of that endpoint's custom hostname, which
makes its effective host the platform one that certificate claims.
Downloads requests then coalesce onto the console connection (the
bridge's auth flow) until the certificate is fixed. The operator
neither detects nor acts on this residual; the guest clears it by
updating the certificate.

**Custom-route publication timing — never cert-first.** The custom Route
claiming a custom host is created only after the cert-bearing rollout has
completed (see "Creation timing" in the route section above): the custom
hostname is simply not published until a ready pod serves its
certificate. During the window the console stays reachable at the
platform hostname through CPO's default Routes.

**Precedence per endpoint**: covering guest certificate > the platform
secret (`--serving-cert-secret` / `--downloads-serving-cert-secret`, the
CPO-provided certificates, always the fallback) — for the RESOLVED
hostname, custom or platform: a guest certificate covering the platform
hostname mounts too (the fold equivalence above). The custom Route
follows the custom hostname with the reserved-platform-label guard and
the creation-timing gate intact; only the certificate source changes.

**Platform hostname preservation.** The platform default hostname stays
published and stable as the customer CNAME target through CPO's own
machinery — the default Routes are CPO's and never move: while a custom
hostname is served, the platform hostname keeps being served by them and
the custom hostname is excluded from external-dns by the rendered
`route-visibility: private` label on the operator's custom Routes (part
of the customRoutes contract, above). When the custom hostname retracts,
the custom Route is deleted and nothing customer-owned is published
anymore.

### Contract with the hypershift side (CPO)

- **Default Routes**: CPO owns the `console` and `downloads` Routes in the
  operand (HCP) namespace — platform hostnames, targeting the operator's
  `console` and `downloads` Services on their https
  ports, admission-side labels (the HCP router label, `internal-route`,
  and `private` on private-only HCPs). The operator never touches them.
- **Custom Routes**: the operator owns the custom Routes, created while a
  custom hostname is active and deleted on reversion, targeting the same
  Services, host = the custom hostname. Their complete hypershift-specific
  shape comes from the **customRoutes contract** rendered into the
  `console-scheduling` ConfigMap (`customRoutes.{name, downloadsName,
  tlsTermination, labels}` — see above): CPO does not label the operator's
  custom Routes at all, the Routes are created already-admittable, and a
  re-render is re-applied in full. CPO's stale-`private` cleanup stays
  scoped to its own default Routes and never strips the rendered labels
  off the custom Routes.
- The `console-scheduling` ConfigMap's `scheduling` key carries a
  top-level `oidcIssuerURL` string — the HC-configured OIDC issuer URL
  (e.g. `oidcIssuerURL: https://issuer.example.com`) — which the operator
  reads as the NO_PROXY issuer trust source. Absent means fail closed
  (login rides the tunnel until CPO renders it).
## Deliverables split

Operator (this mode):

- off-cluster bridge config and flags, sidecars, volumes, scheduling,
  ClusterIP service shape, TLS mount, guardrails, URL precedence, the
  per-endpoint guest custom-certificate carries with atomic
  hostname+certificate switching, carry-time SAN validation, the
  platform-domain rule, the
  custom-Routes built from the CPO-rendered customRoutes contract
  (creation-timing gate included), and the Services `console` /
  `downloads` (the redirect machinery is cluster-mode-only: no
  `console-redirect` is created in placement mode, and the operator
  tolerantly removes the name every sync).

CPO / deployer (outside this repo):

- the operator Deployment with the flags and env (`CONSOLE_IMAGE`,
  `DOWNLOADS_IMAGE`, `OAUTH_PROXY_IMAGE` for the downloads TLS sidecar).
  The operand namespace needs a kubernetes running the
  `AuthorizeWithSelectors` feature (beta in 1.34) for the name-scoped
  RBAC — see `examples/placement/role.yaml`;
  the guest kubeconfig injection, the serving-cert secrets — the console
certificate (cert-manager `Certificate` or a reused platform wildcard;
`kubernetes.io/tls` with `tls.crt`/`tls.key`, covering only the console
hostname) and the downloads certificate (same shape, covering only the
downloads hostname; `--downloads-serving-cert-secret` names it, default
`console-downloads-serving-cert`), the `root-ca` / `service-serving-ca` ConfigMaps,
  the `console-scheduling` template (including the `customRoutes` contract:
  names, tlsTermination, labels), the DEFAULT `console`/`downloads` Routes
  (platform hostnames, targeting the operator's Services, admission-side
  labels), the router → console:8443 NetworkPolicy, management-side RBAC
  (the
  `examples/placement/` Role applied in the HCP namespace — the dual-api
  Role shape plus the Route writes for the placement route controller,
  minus the ServiceAccount rules), and the guest-side OIDC client
  registration on the
  Authentication CR (the client secret itself is carried by the operator;
  see the next section).

## OAuth client secret carry

The console bridge consumes the OAuth client credentials from the
`console-oauth-config` Secret in the operand namespace (volume
`/var/oauth-config`, key `clientSecret`). In placement mode the source of
truth is the guest: the console's client registration in
`Authentication.spec.oidcProviders[].oidcClients[]`
(componentNamespace `openshift-console`, componentName `console`) with its
client secret in a Secret of the guest `openshift-config` namespace (key
`clientSecret`). The `oauthclientsecret` controller carries exactly that
value across the two APIs — same direction as the config→deployment
ConfigMap copies (`oauth-serving-cert`, `default-ingress-cert`): the read
is served by the config-side informers, the write by the deployment
client, so the copy is the operand-side object.

Two properties make the carry safe:

- **Restart on change**: the deployment carries
  `console.openshift.io/oauth-secret-version` with the operand-side copy's
  resource version and the bridge reads the secret file only at startup;
  a changed secret value rolls the pod through the annotation. This works
  unchanged for the cross-API copy — the annotation tracks the
  deployment-side resource version, which changes only when the applied
  content changes. The `oidcsetup` controller reports the setup Available
  only once the running deployment carries the current version.
- **Fail-soft before the registration exists**: until the guest registers
  the console client, there is no secret to copy. The sync loop does not
  block on the missing operand secret; the console-config serves
  `authType: disabled` and omits the `clientSecretFile` (the bridge reads
  that file unconditionally whenever the config references it), and the
  deployment omits the `/var/oauth-config` volume — so the bridge runs
  without an authenticator. While the registration exists but its
  runtime credential has not landed yet, the wait is surfaced as a
  **Degraded** condition (reason `MissingOIDCClientCredential`) — not
  Progressing — so an admin watching the CR conditions sees it. When
  the registration appears, the landed
  secret re-triggers the sync and the config and deployment regain the
  file and volume, rolling the pod as above. The `oidcsetup` controller
  performs the `Authentication.status.oidcClients` pre-registration the
  CRD's CEL rule requires before the spec entry can be written, reading
  the management state through the placement clamp like every other
  controller.

The registration itself (client ID, client secret, redirect URI) is
admin/CPO input on the guest; the operator only reads and carries it.

## Caveats

- **Thanos/Alertmanager off-cluster URLs are fixed** to the guest service
  DNS names (`thanos-querier.openshift-monitoring.svc:9091`,
  `alertmanager-main.openshift-monitoring.svc:9094`), reached through the
  konnectivity socks5 tunnel; with guest user-workload monitoring disabled
  the Observe metrics/alerts pages degrade.
- Without `--downloads-url` no `ConsoleCLIDownload` CR is synced (there is
  no route to derive the URL from).
- The `trusted-ca-bundle` ConfigMap is still created (inert on non-OpenShift
  management clusters; on an OpenShift management cluster it would inject
  that cluster's trusted CA — harmless but noted).
- Custom hostnames are honored with a guest-carried certificate (see
  "Custom hostname and certificate"); `Ingress` componentRoutes stay
  clamped (no platform-side custom-domain machinery).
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
