#!/usr/bin/env bash
# Provision TLS and plaintext-only External PostgreSQL targets for e2e.
# TLS: external-postgres (verify-full + ca.crt), client CA for cert HBA,
#      and empty odh_client_certificate group.
# Plaintext: external-postgres-plaintext (prefer, no ca.crt) for prefer/allow
#            fallback and ClientCertificateTLSNotReady proofs.
# Does not create a cert-manager Issuer — that belongs to the e2e test after
# the operator namespace exists.
set -euo pipefail

cluster_name="${1:?usage: setup-external-postgres.sh KIND_CLUSTER}"
current_context="$(kubectl config current-context)"
if [[ "$current_context" != "kind-$cluster_name" ]]; then
  printf 'expected context kind-%s, got %s\n' "$cluster_name" "$current_context" >&2
  exit 1
fi

tls_namespace=external-postgres
tls_host=external-postgres.external-postgres.svc.cluster.local
plaintext_namespace=external-postgres-plaintext
plaintext_host=external-postgres.external-postgres-plaintext.svc.cluster.local
workdir="$(mktemp -d)"
trap 'rm -rf "$workdir"' EXIT

# Server TLS material (admin Secret ca.crt / sslrootcert). Separate from the
# client CA used for certificate authentication (ssl_ca_file).
openssl req -x509 -newkey rsa:2048 -nodes -days 1 \
  -keyout "$workdir/server.key" -out "$workdir/server.crt" \
  -subj "/CN=$tls_host" \
  -addext "subjectAltName=DNS:$tls_host" \
  -addext 'basicConstraints=critical,CA:TRUE' >/dev/null 2>&1

# Client CA for hostssl ... cert. cert-manager CA Issuer Secrets use tls.crt
# and tls.key; ssl_ca_file is the certificate only.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 \
  -keyout "$workdir/client-ca.key" -out "$workdir/client-ca.crt" \
  -subj '/CN=e2e-external-client-ca' \
  -addext 'basicConstraints=critical,CA:TRUE' >/dev/null 2>&1

tls_password="$(openssl rand -hex 24)"
plaintext_password="$(openssl rand -hex 24)"

kubectl create namespace "$tls_namespace"
kubectl create secret generic external-postgres-tls -n "$tls_namespace" \
  --from-file=tls.crt="$workdir/server.crt" \
  --from-file=tls.key="$workdir/server.key"
kubectl create secret generic external-postgres-client-ca -n "$tls_namespace" \
  --from-file=tls.crt="$workdir/client-ca.crt" \
  --from-file=tls.key="$workdir/client-ca.key"
kubectl create secret generic external-postgres-admin -n "$tls_namespace" \
  --from-literal=host="$tls_host" \
  --from-literal=port=5432 \
  --from-literal=user=postgres \
  --from-literal=password="$tls_password" \
  --from-literal=dbname=postgres \
  --from-literal=sslmode=verify-full \
  --from-file=ca.crt="$workdir/server.crt"

kubectl apply -n "$tls_namespace" -f - <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: external-postgres
spec:
  replicas: 1
  selector:
    matchLabels:
      app: external-postgres
  template:
    metadata:
      labels:
        app: external-postgres
    spec:
      containers:
        - name: postgres
          image: postgres:16
          command:
            - /bin/bash
            - -ec
            - |
              cp /tls-source/tls.crt /var/lib/postgresql/server.crt
              cp /tls-source/tls.key /var/lib/postgresql/server.key
              # ssl_ca_file is the client CA certificate only (not the key).
              cp /client-ca-source/tls.crt /var/lib/postgresql/client-ca.crt
              chown postgres:postgres \
                /var/lib/postgresql/server.crt \
                /var/lib/postgresql/server.key \
                /var/lib/postgresql/client-ca.crt
              chmod 600 /var/lib/postgresql/server.key
              exec docker-entrypoint.sh postgres \
                -c ssl=on \
                -c ssl_cert_file=/var/lib/postgresql/server.crt \
                -c ssl_key_file=/var/lib/postgresql/server.key \
                -c ssl_ca_file=/var/lib/postgresql/client-ca.crt
          env:
            - name: POSTGRES_USER
              value: postgres
            - name: POSTGRES_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: external-postgres-admin
                  key: password
          ports:
            - containerPort: 5432
              name: postgres
          readinessProbe:
            exec:
              command: [/bin/sh, -ec, 'pg_isready -U postgres']
            periodSeconds: 2
          volumeMounts:
            - name: tls-source
              mountPath: /tls-source
              readOnly: true
            - name: client-ca-source
              mountPath: /client-ca-source
              readOnly: true
      volumes:
        - name: tls-source
          secret:
            secretName: external-postgres-tls
        - name: client-ca-source
          secret:
            secretName: external-postgres-client-ca
---
apiVersion: v1
kind: Service
metadata:
  name: external-postgres
spec:
  selector:
    app: external-postgres
  ports:
    - port: 5432
      targetPort: postgres
EOF

kubectl create namespace "$plaintext_namespace"
kubectl create secret generic external-postgres-admin -n "$plaintext_namespace" \
  --from-literal=host="$plaintext_host" \
  --from-literal=port=5432 \
  --from-literal=user=postgres \
  --from-literal=password="$plaintext_password" \
  --from-literal=dbname=postgres \
  --from-literal=sslmode=prefer

kubectl apply -n "$plaintext_namespace" -f - <<'EOF'
apiVersion: apps/v1
kind: Deployment
metadata:
  name: external-postgres
spec:
  replicas: 1
  selector:
    matchLabels:
      app: external-postgres
  template:
    metadata:
      labels:
        app: external-postgres
    spec:
      containers:
        - name: postgres
          image: postgres:16
          env:
            - name: POSTGRES_USER
              value: postgres
            - name: POSTGRES_PASSWORD
              valueFrom:
                secretKeyRef:
                  name: external-postgres-admin
                  key: password
          ports:
            - containerPort: 5432
              name: postgres
          readinessProbe:
            exec:
              command: [/bin/sh, -ec, 'pg_isready -U postgres']
            periodSeconds: 2
---
apiVersion: v1
kind: Service
metadata:
  name: external-postgres
spec:
  selector:
    app: external-postgres
  ports:
    - port: 5432
      targetPort: postgres
EOF

kubectl rollout status deployment/external-postgres -n "$tls_namespace" --timeout=5m
kubectl rollout status deployment/external-postgres -n "$plaintext_namespace" --timeout=5m

# Prepend group HBA lines above the image catch-all. Do not replace pg_hba.conf
# (that would drop local trust and IPv6 password clients).
kubectl exec -n "$tls_namespace" deploy/external-postgres -- bash -ec '
  set -euo pipefail
  hba="${PGDATA:?}/pg_hba.conf"
  if ! grep -q "odh_client_certificate" "$hba"; then
    tmp="$(mktemp)"
    cat >"$tmp" <<'"'"'HBA'"'"'
hostssl all +odh_client_certificate 0.0.0.0/0 cert
hostssl all +odh_client_certificate ::0/0     cert
host    all +odh_client_certificate 0.0.0.0/0 reject
host    all +odh_client_certificate ::0/0     reject
HBA
    cat "$hba" >>"$tmp"
    cat "$tmp" >"$hba"
    rm -f "$tmp"
  fi
  psql -U postgres -v ON_ERROR_STOP=1 -c "SELECT pg_reload_conf()"
  psql -U postgres -v ON_ERROR_STOP=1 <<'"'"'SQL'"'"'
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '"'"'odh_client_certificate'"'"') THEN
    CREATE ROLE odh_client_certificate NOLOGIN;
  END IF;
END
$$;
SQL
'
