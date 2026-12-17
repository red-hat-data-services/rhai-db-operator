---
description: Configure an External DatabaseProvider for DatabaseClaim client-certificate login.
audience: [human, ai]
load: When configuring External clientAuth or ClientCertificate claims against External providers
---

# External client-certificate login

Administrators configure PostgreSQL and a cert-manager Issuer so opted-in
`DatabaseClaim`s can authenticate with a client certificate instead of a
password. Claim API shape and Secret keys are in
[Installation and usage](installation-and-usage.md) and the
[credential contract](../ARCHITECTURE.md#credential-contract).

This guide covers External providers on PostgreSQL 16 or newer. Certificate
claims on older External servers report `ClientCertificatePostgresVersionUnsupported`.
Those servers can still serve password claims. `SchemaClaim` uses password
authentication. See [Installation and usage](installation-and-usage.md#request-a-database)
for Internal provider setup.

## Configure the provider

1. Create a namespaced cert-manager **CA** `Issuer` in the **operator
   namespace**. Point `spec.ca.secretName` at a Secret with `tls.crt` /
   `tls.key` for a dedicated **client** CA (not the server CA). If
   `tls.crt` is a multi-certificate PEM bundle, put the **signing** CA
   first; the operator trusts only that first certificate when verifying
   claim client leaves.
2. On the External provider, set `spec.external.clientAuth.issuerRef` to that
   Issuer (`kind` omitted or `Issuer`; `ClusterIssuer` is rejected; `group`
   omitted or `cert-manager.io`).
3. Restrict `Certificate` / `CertificateRequest` creation in the operator
   namespace, and read access to the CA Secret, to the operator and cluster
   administrators. Tenants must not mint certs for another claim's login.
   Also deny tenants get/list/watch (and Pod mounts) of each claim's
   issuance Secret in the operator namespace (`ClientCertificateName(uid)`,
   which holds `tls.key`); only the operator and cluster administrators
   may read those Secrets.

The admin connection Secret must include a parseable server `ca.crt` so the
claim can publish `sslmode=verify-full`. That mode also requires the External
server to run with `ssl = on`, a server certificate whose name matches the
configured `host`, and an admin Secret `ca.crt` that signs that certificate —
otherwise clients cannot satisfy `verify-full` no matter how correct the
Secret keys look.

## Two CAs

| Trust | Where | Purpose |
| --- | --- | --- |
| **Client** CA | PostgreSQL `ssl_ca_file` (certificate only) and the Issuer CA Secret | Postgres verifies the leaf the operator publishes |
| **Server** CA | Admin Secret `ca.crt` → claim Secret `ca.crt` | Client verifies the server (`verify-full`) |

Mixing these files is the usual misconfiguration: `ssl_ca_file` is not the
admin Secret's server `ca.crt`.

## Role mapping and HBA

For each ClientCertificate claim the operator:

- Creates a LOGIN with CN = role = `c_<claim UID with hyphens as _>` and
  `PASSWORD NULL`
- Ensures the NOLOGIN group `odh_client_certificate` and grants the claim
  role membership with `INHERIT FALSE, SET FALSE`. The group selects the HBA
  line. Members do not inherit its privileges and cannot `SET ROLE` to it.

Administrators **prepend** these lines **above** the instance's existing
catch-all. Do not replace `pg_hba.conf` with a short file; stock images keep
`local` and `host all all all scram-sha-256` (IPv4 and IPv6) for password
clients and local access.

```text
hostssl all +odh_client_certificate 0.0.0.0/0 cert
hostssl all +odh_client_certificate ::0/0     cert
host    all +odh_client_certificate 0.0.0.0/0 reject
host    all +odh_client_certificate ::0/0     reject
# then existing local + host all all all scram-sha-256 (unchanged)
```

Reload and verify (Postgres does not apply `pg_hba.conf` edits until
reload). Expect no rows from the error query:

```sql
SELECT pg_reload_conf();
SELECT error FROM pg_hba_file_rules WHERE error IS NOT NULL;
```

A stale HBA is the usual cause of `Provisioned=True` with failed cert
logins.

## Privileges

The admin role used by the provider must be able to create and drop LOGIN
roles, grant on the claim database, create the NOLOGIN group, grant
membership, and drop those roles on claim cleanup. Superuser is enough;
narrower grants are follow-up.

## Rotating the client CA

The operator requires each published leaf to chain to the **current** Issuer
signing CA (first PEM cert in the Issuer CA Secret). Replacing that CA does
**not** re-issue leaves by itself; cert-manager renews on each Certificate's
schedule. Until a new leaf is issued, **every** ClientCertificate claim can
flip to `Provisioned=False` / `CertificateInvalid` at once. That mass flip is
expected (the old pair was valid under the previous CA), not an operator
regression.

Do **not** point Postgres `ssl_ca_file` at only the new CA before clients
have new leaves — existing connections will fail with `unknown ca`. Stage
trust, renew, verify, then drop the old CA:

1. **Stage PostgreSQL trust.** Append the **new** client CA to `ssl_ca_file`
   (keep the old CA). Reload Postgres so both old and new leaves verify at
   connect time.
2. **Switch the Issuer signing CA.** Update the Issuer CA Secret so the
   **new** signing CA is first in `tls.crt` (with matching `tls.key`). Expect
   the mass `CertificateInvalid` flip until step 3 completes.
3. **Trigger renewal.** For each affected claim, force re-issuance (for
   example delete the issuance Secret `cc-<claim-uid>` in the operator
   namespace — same name as the Certificate) **or** wait for cert-manager's
   normal renewal window. When the new leaf appears, the operator
   republishes the claim Secret and `Provisioned` can return to `True`.
4. **Verify every consumer.** Confirm claims are `Provisioned=True`. Then
   reload or restart **every** replica that mounts the claim Secret and
   confirm each can open a new connection and query. Spot-checking a few
   Pods is not enough: a replica that still holds the old leaf keeps working
   until step 5.
5. **Remove the old CA** from `ssl_ca_file` and reload Postgres. For a
   **planned** rotation, wait until step 4 finishes; removing trust early
   breaks any client still presenting an old leaf. For a **compromised** old
   CA key, remove that CA and reload promptly — an attacker with the key can
   mint a leaf for an existing claim role while Postgres still trusts it.
   Clients that have not yet received a new leaf will fail until they do.

## Failures — two places to look

`Provisioned=True` means the operator published a Secret. It does **not**
mean PostgreSQL accepted a certificate login. Check the claim first; if it
is provisioned, use the **client connect error**.

### Operator (`Provisioned=False`)

| Situation | Reason |
| --- | --- |
| Provider has no `clientAuth` | `ClientCertificateNotSupported` |
| PostgreSQL older than 16 | `ClientCertificatePostgresVersionUnsupported` |
| Issuer missing in operator namespace | `IssuerNotFound` |
| cert-manager CRDs absent | `CertManagerUnavailable` |
| Admin Secret missing `ca.crt` | `ClientCertificateTLSNotReady` |
| `ca.crt` not PEM | `ClientCertificateServerTrustInvalid` |
| Certificate not issued yet, or Issuer CA Secret (`spec.ca.secretName`) missing/empty | `CertificateNotReady` |
| Bad/expired pair, wrong CN, unparseable Issuer CA, leaf not signed by that CA, or client CA rotated before re-issuance ([rotation](#rotating-the-client-ca)) | `CertificateInvalid` |

### Connect-time (claim may be `Provisioned=True`)

| Backend gap | Client reports |
| --- | --- |
| HBA group lines missing, or user not in `odh_client_certificate` | `fe_sendauth: no password supplied` (scram catch-all; cert Secret has no password) |
| Group member, certificate CN is a different role | `FATAL: certificate authentication failed` |
| `ssl_ca_file` missing or not this Issuer's client CA | TLS `unknown ca` / `certificate verify failed` |
| Claim `ca.crt` does not match the **server** certificate | `verify-full` server-certificate failure |

Fix connect-time gaps with the [two CAs](#two-cas) table and the [HBA](#role-mapping-and-hba) snippet.
