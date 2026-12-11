# Dual-API mode

The console-operator can read custom resources and cluster configuration
from one API server (the **config API**) and apply the console operand
workloads to another (the **deployment API**). Both default to the local
in-cluster configuration, so with no flags set the operator behaves exactly
as before.

Primary use case: running the operator and the console bridge control-plane
side (e.g. HyperShift hosted control planes) while the custom resources,
cluster config and status stay in the cluster that faces the users. The
mechanism is generic "manage the console on a remote cluster", after the
cluster-network-operator's `--extra-clusters` pattern.

## Flags

```
--config-kubeconfig=<path>      # API serving CRs and cluster config; empty = in-cluster
--deployment-kubeconfig=<path>  # API receiving operand workloads; empty = in-cluster
--operand-namespace=<name>      # operand namespace; see "Operand namespace" below
```

- Both flags default to empty (in-cluster configuration).
- **Dual mode** is active when the two flags resolve to different kubeconfig
  files (exactly one flag set, or both set to different files). Pointing a
  flag at the same cluster the operator runs in still selects dual mode.
- With both flags unset, the same REST config pointers reach the same client
  constructors as before and the two internal kube clients alias one
  instance; single-cluster behavior is unchanged.

## Operand namespace

The operand namespace — where the deployment API receives the console
Deployment, Services, ConfigMaps, Secrets, ServiceAccounts, PDBs and Routes
— is resolved in this order:

1. the `--operand-namespace` flag;
2. the `OPERAND_NAMESPACE` environment variable, which deployers set via
   the downward API (`fieldRef: metadata.namespace`) so that on a hosted
   control plane the operand lands in the operator's own HCP namespace
   with no flag at all;
3. the `openshift-console` constant (default). The constant fallback
   preserves single-cluster behavior exactly: the operator's own namespace
   is `openshift-console-operator`, never the operand namespace, so the env
   var is only present where a deployer deliberately set it.

Multiple hosted clusters share one management cluster; a fixed
`openshift-console` operand namespace would collide across hosted control
planes, which is why the parameterization exists.

**Identity does not follow the operand namespace.** The bridge's identity in
the config cluster is pinned to `openshift-console`
(`api.ConfigClusterConsoleNamespace`): the `ComponentNamespace` written to
`Authentication.status.oidcClients`, the namespace its
`GetOIDCClientConfig` lookups match against, and the guest `console`
ServiceAccount the OIDC token-minter targets. Registering that identity in a
parameterized namespace would break OIDC. Concretely: OIDC client config
lookups and Authentication status writes stay `openshift-console` while
operand objects move to the parameterized namespace.

Caveats:

- **Default route hostname derives from the namespace**
  (`console-<namespace>.<domain>`, externally visible). Renaming the
  operand namespace therefore renames the default route host wherever
  routes are managed (single-cluster mode with a renamed namespace; dual
  mode gates routes off anyway).
- `ClusterOperator/console` related objects reference the operand
  namespace. In dual mode the status is written to the config cluster,
  where that namespace may not exist; the reference is informational only.
- The deployment-cluster Role (`examples/dual-api/role.yaml`) must be
  applied in the parameterized namespace.

## What lives on which API

Config API (reads and status writes):

- `operator.openshift.io/v1` Console `cluster`, `config.openshift.io/v1`
  resources (Infrastructure, ClusterVersion, Ingress, Proxy, OAuth,
  Authentication, FeatureGate, APIServer, Console, ClusterOperator `console`,
  OLMConfig), `console.openshift.io/v1` resources (ConsolePlugin,
  ConsoleCLIDownload, ConsoleNotification), `oauth.openshift.io/v1`
  OAuthClient `console`
- Secrets/ConfigMaps in `openshift-config`, `openshift-config-managed`,
  `openshift-console-operator` (telemetry-config) and the telemeter-client
  Deployment in `openshift-monitoring`
- Nodes (the config cluster's fleet; feeds `nodeArchitectures` and
  `nodeOperatingSystems` in console-config)
- `public-console-config` in `openshift-config-managed`,
  `Authentication.status.oidcClients`, `ClusterOperator/console` status

Deployment API (operand workloads, all in the operand namespace —
`openshift-console` by default, see "Operand namespace"):

- Deployment `console` and `downloads`, Services, ConfigMaps
  (`console-config`, `service-ca`, `trusted-ca-bundle`, the copied OIDC CA),
  Secrets (`console-oauth-config`, `session-secret`, `console-serving-cert`
  read), ServiceAccounts, PodDisruptionBudgets
- Leader election lease, events and health/metrics endpoints stay on the
  cluster the operator pod runs in

## Behavior differences in dual mode

- **Owner references are omitted** on operand objects. The Console CR's UID
  does not exist on the deployment cluster and its garbage collector would
  treat the dependents as orphans to delete. Stale owner references on
  existing operands are stripped.
- **Route and health-check controllers are disabled.** Route hostnames and
  certificates derive from config-side `Ingress` and `IngressController`
  objects but Routes are exposure objects on the deployment cluster;
  whoever deploys the operand there owns its Routes (the HyperShift
  control-plane operator does). No Routes are created or updated in dual
  mode, but the deployment identity still needs **read-only**
  `route.openshift.io` access (`get`/`list`/`watch` in the operand
  namespace): the console operator, OAuthClients and CLI-downloads
  controllers watch Routes to discover hostnames, and a controller whose
  informer cannot sync exits the process after its cache-sync timeout — see
  `examples/dual-api/role.yaml`. Because no route controller computes the
  console URL anymore, `spec.ingress.consoleURL` on the Console CR must be
  set by the deployer — without it the main sync loop exits early and no
  operand is applied.
- **Deployment-side Secret informers are name-scoped.** The operand
  namespace on the deployment cluster is a foreign namespace — in
  control-plane placement it is the HCP namespace, whose other Secrets
  (service-network-admin kubeconfigs, KAS/etcd key material) the console
  operator has no business reading. Every Secret the operator consumes
  there is accessed by a fixed name, so in dual mode each gets one informer
  per name (field selector `metadata.name`): the API server only serves and
  the informer cache only holds those objects. Every other operand kind
  (ConfigMaps — including the OIDC provider CA and custom-logo copies that
  land there under guest-chosen names — Services, Deployments, PDBs, Routes
  and ServiceAccounts) uses standard namespace-scoped informers. See
  `pkg/console/starter/namescoped.go`.
  Single-cluster mode keeps the namespace-wide informers unchanged.
- **telemetry-config** is read from the config cluster's
  `openshift-console-operator` namespace. Dual-mode deployments wanting
  telemetry must provide it there.
- **FeatureGate version coupling:** at startup the operator needs its own
  release version present in the config cluster's FeatureGate status or it
  exits after one minute. Keep the operator release aligned with the config
  cluster's release payload.
- **ClusterOperator related objects** reference namespaces on the config
  cluster; must-gather output reflects that.
- The migration cleanup controller deletes in `openshift-console-operator`
  on the cluster the pod runs in, using the pod's own in-cluster
  credentials.

## Failure semantics

- A config API outage degrades the operator the same way an API-server
  outage does today: informers retry, syncs fail, conditions go Degraded,
  operands keep running. The startup reads (Infrastructure, ClusterVersion,
  FeatureGates) block startup with pod backoff.
- `console-oauth-config` (deployment) holds a value copied from a config API
  Secret; deleting the source Secret gates the deployment workload
  (`oauthclientsecret` controller owns that copy).

## Rollback

Remove both flags from the operator Deployment's args. What that alone
achieves depends on the topology:

- **Both APIs were the same cluster** (e.g. the local development setup):
  removing the flags is sufficient. The operator keeps managing the same
  objects and re-adds owner references on the next apply.
- **The deployment API was a separate cluster**: removing the flags makes
  the operator reconcile operands on its own cluster only. It does **not**
  adopt, migrate or clean up the operands on the remote deployment cluster.
  To retire them, first set the Console CR's `managementState` to `Removed`
  while still in dual mode (the operator deletes the operands from the
  deployment API), then remove the flags and set `managementState` back to
  `Managed`.

Operand objects that already carry a Console owner reference from a
previous single-API deployment keep it: the apply merge preserves existing
references when the desired list is empty (the serviceaccounts controller
and the OIDC CA copy strip theirs explicitly). If the referenced Console CR
does not exist on the deployment cluster, its garbage collector removes
such dependents once and the operator recreates them without owner
references.

## Developer workflow

The same split simplifies running the operator locally during development:
point `--config-kubeconfig` at a remote OpenShift cluster (with the payload
ClusterRoles bound to that kubeconfig's identity) and leave the deployment
side on a local cluster, and the operator reconciles real cluster config
while applying the operand workloads next to your editor — no image build
and deploy cycle. The deployment side still has to serve the core API groups
the operand uses plus a readable `route.openshift.io` (a CRD is enough —
the route controllers are disabled, but three controllers still *watch*
Routes), so a plain kube cluster works with the route CRD installed. On a
plain kube cluster you must also provide the `console-serving-cert` TLS
secret in `openshift-console` yourself (normally the service-ca operator
creates it from the Service annotation): the sync loop blocks on that
secret before applying the Deployment.

## Example RBAC

See `examples/dual-api/` for the deployment cluster: a namespaced Role for
the operand kinds (including events for the recorder) plus read-only Route
access, a Role in the operator's own namespace (leader election, events, pod
owner-ref resolution, migration cleanup), and the standard
`extension-apiserver-authentication-reader` binding in `kube-system` that
metrics/healthz serving requires. The config cluster needs the existing
payload ClusterRoles bound to the kubeconfig's identity, which already
include cluster-scoped Node list/watch for the config-side informer.

The operand Role mirrors the informer scoping: only Secret list/watch is
name-restricted through `resourceNames` (the Secret informers'
field-selected list/watch requests authorize against those rules on
clusters running the `AuthorizeWithSelectors` feature — beta in kubernetes
1.34; on older clusters grant Secret list/watch unscoped). Every other
kind is listed namespace-wide by standard informers and stays wide, and
`create` cannot be name-restricted. ConfigMaps and events stay wide for
the guest-chosen OIDC CA and custom-logo names. See the Role header for
the details.

One inherent warning: library-go's startup topology detection reads
`Infrastructure` through the operator's own credentials (the deployment
API) before the split exists; in dual mode that read is not authorized and
leader election falls back to HA values. Harmless.

## Scope

Stage 1 (dual kubeconfig APIs) and stage 2 (operand-namespace
parameterization with the identity-literal split) are included here, plus
the [control-plane placement mode](control-plane-placement.md) that builds
on them. The HyperShift CPO component itself is a different repo.
