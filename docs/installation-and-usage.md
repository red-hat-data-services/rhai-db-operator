---
description: Install and operate the Open Data Hub database operator.
audience: [human]
load: When installing, configuring, or operating the database service
---

# Installation and usage

The database operator runs as an OpenShift AI module and provides PostgreSQL providers and
namespaced database claims.

## Prerequisites

- An OpenShift cluster with the OpenShift AI Operator release that includes the `databaseservice` module.
- An OpenShift version supported by that OpenShift AI release; use its version-specific installation guide.
- Cluster administrator access to enable the module or install the chart and its CRDs.
- A working storage class for the default Internal PostgreSQL provider.
- Helm when installing the standalone chart.
- cert-manager installed on the cluster when installing the standalone chart.

Follow the [installation instructions for your OpenShift AI release](https://docs.redhat.com/en/documentation/red_hat_openshift_ai_self-managed/).
The database module's `DataScienceCluster` setting is available in operator releases that include
the [database service component](https://github.com/opendatahub-io/opendatahub-operator/blob/main/api/components/v1alpha1/databaseservice_types.go).

## Enable the module

After installing the OpenShift AI Operator, set the database module to `Managed` on the
`DataScienceCluster`:

```sh
oc patch datasciencecluster default-dsc --type=merge \
  -p '{"spec":{"components":{"databaseservice":{"managementState":"Managed"}}}}'
oc wait --for=condition=Ready databaseservice/default-db-operator --timeout=5m
```

For standalone evaluation or development, install the chart directly; the operator
installs the infrastructure CRDs itself as module operands once the singleton exists,
so no manual CRD installation is required. Setting the module to `Removed` prunes
them again (after any remaining claims and providers are deleted, since CRD removal
cascades every instance).

The chart does not set a namespace in `values.yaml`; install it in `odh-db-operator-system`,
the namespace used by the Kustomize bundle, or choose another namespace:

```sh
helm install opendatahub-db-operator config/chart --create-namespace --namespace odh-db-operator-system
```

Apply the `DatabaseService` singleton and wait for it to become Ready:

```sh
kubectl apply -f - <<'EOF'
apiVersion: services.platform.opendatahub.io/v1alpha1
kind: DatabaseService
metadata:
  name: default-db-operator
EOF
kubectl wait --for=condition=Ready databaseservice/default-db-operator --timeout=5m
```

Helm installs the `DatabaseService` CRD on first install but skips CRD changes on upgrade. Apply an
updated schema separately with `kubectl apply -f config/chart/crds/` alongside `helm upgrade`. The
infrastructure CRDs upgrade automatically: the operator re-applies them via server-side apply on
every reconcile, so a `helm upgrade` that ships updated embedded manifests takes effect on the next
reconciliation without manual intervention.

## Configure a provider

`DatabaseService` creates an Internal `DatabaseProvider` named `rhai-db` and its single-replica
PostgreSQL workload in the operator namespace. The workload uses the cluster's default storage
class and requests 20Gi. Set `config.default-provider-name` during Helm installation to choose
another name; changing it after the service has initialized is rejected. Check
`oc get databaseproviders` and the service's `DefaultProviderReady` condition while the
workload starts.

Create additional `DatabaseProvider` resources when a claim needs a different backend. This
example provisions an Internal PostgreSQL instance using the cluster's default storage class;
set `storageClassName` when a different class is required:

```yaml
apiVersion: infrastructure.opendatahub.io/v1alpha1
kind: DatabaseProvider
metadata:
  name: app-postgres
spec:
  type: Internal
  internal:
    storage:
      size: 20Gi
```

Apply the provider manifest with `oc apply -f databaseprovider.yaml`.

Internal providers are single-instance PostgreSQL services. On OpenShift, the Helm chart
installs a shared SecurityContextConstraints and use ClusterRole limited to UID/GID 26;
the operator creates a dedicated ServiceAccount per provider and binds it to that SCC.
When the ODH platform operator deploys this module, it passes
`RELATED_IMAGE_POSTGRESQL_16_IMAGE` to the module Deployment when the release supplies it;
Internal providers then use that mirrored image unless `postgres-image` is configured explicitly.
For a standalone disconnected installation, set `operator.image.ref` and
`config.postgres-image` to digest-pinned images available in the cluster's mirror registry.
The SCC template is included when the cluster advertises `security.openshift.io/v1`
(standalone `helm install`/`upgrade`) or when
`openshift.securityContextConstraints=true` (required for the ODH operator's offline
chart render, which does not populate Helm Capabilities). On Kind or vanilla Kubernetes
the SCC is omitted. For a Kustomize OpenShift deploy, also apply `config/openshift`.

The ServiceMonitor and its service-ca resources follow the same platform boundary. Standalone
Helm renders them when the cluster advertises `security.openshift.io/v1`; the ODH operator's
offline render must set `openshift.serviceCA=true`. Set
`monitoring.serviceMonitor.collector.serviceAccount.name` and `.namespace` when the scraper
uses a collector identity other than the chart default.

For an administrator-managed database, configure an External provider with a connection Secret
instead. See the [provider API](../api/infrastructure/v1alpha1/databaseprovider_types.go)
for the supported fields.

## Request a database

Create a namespaced `DatabaseClaim` for a database on the default provider. The provider must
already contain the requested database or permit the claim to create it:

```yaml
apiVersion: infrastructure.opendatahub.io/v1alpha1
kind: DatabaseClaim
metadata:
  name: app-db
  namespace: my-app
spec:
  database: app
  access: ReadWrite
```

Password authentication is the default. For a client-certificate login, the bound
provider must opt in with `clientAuth`, and the claim sets:

```yaml
spec:
  database: app
  auth:
    method: ClientCertificate
```

`auth.method` cannot change after the claim is created. The Secret then omits
`password` and includes `tls.crt`/`tls.key` with `sslmode=verify-full`.

For an External provider, set `spec.external.clientAuth.issuerRef` to a
namespaced cert-manager `Issuer` in the operator namespace before claims opt in.
Administrators must also configure PostgreSQL 16 or newer with client-CA trust, group HBA, and
privileges; see
[External client-certificate login](external-client-certificates.md).

For an Internal provider, set `spec.internal.clientAuth: {}` and enable
`spec.internal.tls` on the provider. The operator creates a dedicated client CA
and namespaced Issuer in the operator namespace. Restrict access to the signing
Secret and to certificate issuance in that namespace. Deny tenants `get`, `list`,
and `watch` access to each claim's issuance Secret (`cc-<claim UID>`) in the
operator namespace and prevent tenants from mounting these Secrets in Pods. The
issuance Secrets contain `tls.key` and are accessible only to the operator,
cert-manager, and cluster administrators. PostgreSQL trusts the public client CA,
and claim Secrets carry the CA that consumers use to verify the server.

Enabling or disabling client authentication restarts the single PostgreSQL pod.
The operator upgrade that introduces the managed login rules also restarts
existing Internal PostgreSQL pods. The provider reuses its PVC and existing
password credentials. Internal providers running PostgreSQL 15 or older use the
image's password rules and retain configured server TLS. Certificate claims on
those providers report `ClientCertificatePostgresVersionUnsupported`.

Check `ClientAuthReady` for PostgreSQL certificate login readiness and
`ClientCertificateIssuanceReady` for signer errors and the client CA's expiry date.
During a signer outage, claims keep `Provisioned=True` while PostgreSQL still
accepts their published credentials. When public client trust is unavailable,
PostgreSQL continues to serve password claims and rejects certificate-only roles.
See [Replace an Internal client CA](#replace-an-internal-client-ca) for recovery.

Before enabling Internal client authentication, check password-based clients
that already present a TLS client certificate. PostgreSQL checks any certificate
presented during the TLS handshake against the provider's client CA. It rejects
an untrusted certificate before password authentication starts.
[PostgreSQL server TLS](https://www.postgresql.org/docs/16/ssl-tcp.html#SSL-CLIENT-CERTIFICATES)

For libpq password connections, set `sslcertmode=disable` or
`PGSSLCERTMODE=disable` if your libpq version supports it. With older versions,
clear the connection's `sslcert` and `sslkey` settings and the `PGSSLCERT` and
`PGSSLKEY` environment variables. Run the client with a profile that has no
certificate at libpq's default path, such as `~/.postgresql/postgresql.crt`.
Keep `sslmode=verify-full` and the server CA configured for these connections.
[libpq connection options](https://www.postgresql.org/docs/16/libpq-connect.html#LIBPQ-CONNECT-SSLCERTMODE) ·
[libpq certificate files](https://www.postgresql.org/docs/16/libpq-ssl.html#LIBPQ-SSL-CLIENTCERT)

Apply the claim and check its `Provisioned` condition. The operator writes connection credentials to
a Secret in the claim's namespace; by default, the Secret has the same name as the claim:

```sh
oc apply -f databaseclaim.yaml
oc get databaseclaim app-db -n my-app -o yaml
oc get secret app-db -n my-app
```

The Secret contains discrete PostgreSQL connection fields. See the [credential contract](../ARCHITECTURE.md#credential-contract)
for field names and TLS behavior.
For a runnable component example using a `SchemaClaim`, migrations, and handling
credential renewals, issuance hold while a published pair still works, and claim
deletion or retain behavior, see [Adopt the database service in a component](component-adoption.md#handle-credential-changes-and-removal).

To use another provider, set `spec.provider.name` or `spec.provider.selector` on the claim.
The same selection applies to `SchemaClaim`. Remove every DatabaseClaim and SchemaClaim —
bound to any provider — before deleting `DatabaseService`; deletion reports `BlockingClaims`
while any claim remains. Delete any DatabaseProvider you created as well: operand removal
is blocked while one exists, because pruning the provider CRD cascades it and its storage.
The internal PVC and admin Secret of the default provider remain after removal so the data
can be recovered or deleted explicitly by an administrator.

## Replace an Internal client CA

For a missing signing Secret, restore its original CA certificate and key from
backup if the CA is still valid. To replace an expired or expiring CA, update
`tls.crt` and `tls.key` together in the `<provider>-client-ca-key` Secret in the
operator namespace. Keep the Secret's provider owner reference and managed
labels. Supply a single self-signed CA certificate with certificate-signing
usage and its matching private key. Leave the provider's client-auth ConfigMap
in place so the operator can retain the previous public CA during the change.

The operator first rolls out PostgreSQL with both roots, then requests new
client certificates from cert-manager. It publishes each replacement after a
successful PostgreSQL login. It removes the previous CA after the affected
claims' credential Secrets contain their replacements. An expired CA cannot
authenticate clients during the overlap. Both trust changes restart the single
PostgreSQL pod, so schedule a maintenance window for a planned replacement.
If the trust ConfigMap is missing or unusable, the operator rebuilds it from the
active signer. A changed signing CA still triggers replacement claim
certificates. If cert-manager uses the previous signer for a replacement, the
operator requests another issuance.

Watch `ClientCertificateIssuanceReady`, `ClientAuthReady`, and each affected
claim's `Provisioned` condition. After its credential Secret updates in place
(`tls.crt` and `tls.key` together), reload or restart each consumer that caches
the old certificate and verify it can open a new connection. See
[Handle credential changes and removal](component-adoption.md#handle-credential-changes-and-removal)
for detection, hold, and deletion behavior. If a claim is still waiting, check
its `cc-<claim UID>` Certificate and the provider's `<provider>-client-ca`
Issuer in the operator namespace.
To roll back while the original CA is still valid, restore its signing pair in
the same Secret. The operator uses the same trust and reissuance sequence.

## Status and limitations

Check provider and claim conditions with `oc get databaseproviders` and
`oc get databaseclaims -A`. The claim's `Provisioned` condition reports whether credentials are
ready for the application.

Internal providers report `OperationalLimitations=True` with `Info` severity in their conditions.
This condition describes the single-instance design and lack of high availability and automated
backup and restore; it does not affect provider readiness or claim provisioning. Choose an
appropriately managed External provider when those capabilities are required.

Inspect the condition and its message with `oc get databaseprovider rhai-db -o yaml`. Dashboards
and automation can display it as administrator guidance; use `Ready` and `Reachable` for health
decisions. Go clients can identify it with
[`ConditionOperationalLimitations`](../api/infrastructure/v1alpha1/databaseprovider_types.go).

External providers remain the administrator's responsibility. Claims retain database data when
deleted by default. See [architecture](../ARCHITECTURE.md#provider-backends)
for the operational boundaries.

## Support and contributing

- Report bugs and request help in [GitHub Issues](https://github.com/opendatahub-io/opendatahub-db-operator/issues).
- Contact the maintainers at [managed-open-data-hub@redhat.com](mailto:managed-open-data-hub@redhat.com).
- See [CONTRIBUTING.md](../CONTRIBUTING.md) for development workflows.
