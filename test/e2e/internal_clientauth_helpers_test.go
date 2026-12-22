/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package e2e

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"maps"
	"math/big"
	"slices"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	dbcontroller "github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	pginstance "github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres/instance"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func verifyInternalClientAuthRollout(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	restCfg *rest.Config,
	provider *infraApi.DatabaseProvider,
	password *corev1.Secret,
	operatorNamespace, image string,
) {
	t.Helper()
	g := NewWithT(t)
	providerKey := client.ObjectKeyFromObject(provider)
	volumeKey := client.ObjectKey{Namespace: operatorNamespace, Name: dbcontroller.InternalPVCName(provider.Name)}
	volume := &corev1.PersistentVolumeClaim{}
	g.Expect(cli.Get(ctx, volumeKey, volume)).To(Succeed())
	volumeUID := volume.UID

	current := &infraApi.DatabaseProvider{}
	g.Expect(cli.Get(ctx, providerKey, current)).To(Succeed())
	before := current.DeepCopy()
	current.Spec.Internal.ClientAuth = &infraApi.InternalProviderClientAuthSpec{}
	g.Expect(cli.Patch(ctx, current, client.MergeFrom(before))).To(Succeed())
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, providerKey, current)).To(Succeed())
		ready := conditions.FindStatusCondition(current, dbcontroller.ConditionClientAuthReady)
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.ObservedGeneration).To(Equal(current.Generation))
		g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "%s", ready.Message)
	}).WithTimeout(3 * time.Minute).Should(Succeed())
	g.Expect(cli.Get(ctx, volumeKey, volume)).To(Succeed())
	g.Expect(volume.UID).To(Equal(volumeUID))

	retainedPassword := &corev1.Secret{}
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(password), retainedPassword)).To(Succeed())
	g.Expect(retainedPassword.UID).To(Equal(password.UID))
	samePassword := bytes.Equal(
		retainedPassword.Data[postgres.SecretKeyPassword], password.Data[postgres.SecretKeyPassword],
	)
	g.Expect(samePassword).To(BeTrue(), "password changed during rollout")
	readOldRow := consumerPod(password.Namespace, password.Name, image, true)
	readOldRow.Name = ""
	readOldRow.GenerateName = "read-retained-data-"
	readOldRow.Spec.Containers[0].Command = []string{consumerShell, shellExitOnError, `
export PGPASSWORD="$DB_PASSWORD" PGSSLMODE="$DB_SSLMODE" PGSSLROOTCERT=/etc/db-trust/ca.crt
query='SELECT value FROM public.claim_contract_test WHERE value = 42 LIMIT 1'
result=$(psql -X -w -At -h "$DB_HOST" -p "$DB_PORT" -U "$DB_USER" -d "$DB_NAME" -c "$query")
test "$result" = 42
`}
	runPod(t, ctx, cli, restCfg, readOldRow)

	cert := provisionInternalCertificateClaim(t, ctx, cli, provider.Name, password.Namespace)
	other := provisionInternalCertificateClaim(t, ctx, cli, provider.Name, password.Namespace)
	foreign := untrustedClientCertificate(t, password.Namespace, string(cert.Data[postgres.SecretKeyUser]))
	g.Expect(cli.Create(ctx, foreign)).To(Succeed())
	runPod(t, ctx, cli, restCfg, certificateLoginPod(cert, other.Name, foreign.Name, image))
	t.Run("force-leaf-renewal", func(t *testing.T) {
		verifyForcedClientCertificateRenewal(t, ctx, cli, restCfg, operatorNamespace, cert, image)
	})
	t.Run("retain-cleanup", func(t *testing.T) {
		cleanupClaim, cleanupSecret := createProvisionedInternalCertificateClaim(t, ctx, cli, provider.Name, password.Namespace)
		adminSecret := &corev1.Secret{}
		g.Expect(cli.Get(ctx, client.ObjectKey{
			Namespace: operatorNamespace,
			Name:      dbcontroller.InternalAdminSecretName(provider.Name),
		}, adminSecret)).To(Succeed())
		adminCopy := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{GenerateName: "retain-cleanup-admin-", Namespace: password.Namespace},
			Type:       adminSecret.Type,
			Data:       adminSecret.Data,
		}
		g.Expect(cli.Create(ctx, adminCopy)).To(Succeed())
		t.Cleanup(func() {
			cleanupCtx, done := context.WithTimeout(context.Background(), 30*time.Second)
			defer done()
			_ = cli.Delete(cleanupCtx, adminCopy)
		})
		verifyClientCertificateRetainCleanup(t, ctx, cli, restCfg, cleanupClaim, cleanupSecret,
			adminCopy.Namespace, adminCopy.Name, operatorNamespace, image, true)
	})
	t.Run("replace-client-ca", func(t *testing.T) {
		verifyInternalClientCARotation(t, ctx, cli, restCfg, provider.Name, operatorNamespace, image, cert, other, foreign.Name)
	})
}

func verifyForcedClientCertificateRenewal(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	restCfg *rest.Config,
	operatorNamespace string,
	claimSecret *corev1.Secret,
	image string,
) {
	t.Helper()
	g := NewWithT(t)

	claim := &infraApi.DatabaseClaim{}
	g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: claimSecret.Namespace, Name: claimSecret.Name}, claim)).To(Succeed())
	g.Expect(claim.UID).NotTo(BeEmpty())

	previous := &corev1.Secret{}
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claimSecret), previous)).To(Succeed())
	previousUID := previous.UID
	previousCert := append([]byte(nil), previous.Data[postgres.SecretKeyTLSCert]...)
	previousKey := append([]byte(nil), previous.Data[postgres.SecretKeyTLSKey]...)
	g.Expect(previousCert).NotTo(BeEmpty())
	g.Expect(previousKey).NotTo(BeEmpty())

	issuanceKey := client.ObjectKey{
		Namespace: operatorNamespace,
		Name:      dbcontroller.ClientCertificateName(claim.UID),
	}
	issuance := &corev1.Secret{}
	g.Expect(cli.Get(ctx, issuanceKey, issuance)).To(Succeed())
	g.Expect(cli.Delete(ctx, issuance, client.Preconditions{UID: &issuance.UID})).To(Succeed())

	renewed := &corev1.Secret{}
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, issuanceKey, issuance)).To(Succeed())
		g.Expect(issuance.Data[postgres.SecretKeyTLSCert]).NotTo(BeEmpty())
		g.Expect(issuance.Data[postgres.SecretKeyTLSKey]).NotTo(BeEmpty())
		g.Expect(bytes.Equal(issuance.Data[postgres.SecretKeyTLSCert], previousCert)).To(BeFalse(),
			"cert-manager must issue a replacement leaf")

		current := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), current)).To(Succeed())
		ready := conditions.FindStatusCondition(current, dbcontroller.ConditionProvisioned)
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "%s", ready.Message)

		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claimSecret), renewed)).To(Succeed())
		g.Expect(renewed.UID).To(Equal(previousUID), "renewal must keep the existing claim Secret")
		g.Expect(bytes.Equal(renewed.Data[postgres.SecretKeyTLSCert], previousCert)).To(BeFalse())
		g.Expect(bytes.Equal(renewed.Data[postgres.SecretKeyTLSKey], previousKey)).To(BeFalse())
		g.Expect(bytes.Equal(renewed.Data[postgres.SecretKeyTLSCert], issuance.Data[postgres.SecretKeyTLSCert])).To(BeTrue())
		g.Expect(bytes.Equal(renewed.Data[postgres.SecretKeyTLSKey], issuance.Data[postgres.SecretKeyTLSKey])).To(BeTrue())
		g.Expect(dbcontroller.CredentialStampMatches(renewed, claim.UID, string(previous.Data[postgres.SecretKeyUser]))).To(BeTrue())
	}).WithTimeout(2 * time.Minute).WithPolling(time.Second).Should(Succeed())

	runPod(t, ctx, cli, restCfg, renewedCertificateConnectPod(renewed, image))
}

// renewedCertificateConnectPod mounts the claim Secret and proves a new
// session can authenticate with the replacement leaf.
func renewedCertificateConnectPod(cert *corev1.Secret, image string) *corev1.Pod {
	pod := consumerPod(cert.Namespace, cert.Name, image, true)
	pod.Name = ""
	pod.GenerateName = "verify-renewed-certificate-"
	container := &pod.Spec.Containers[0]
	container.Command = []string{consumerShell, shellExitOnError, `
export PGHOST="$DB_HOST" PGPORT="$DB_PORT" PGDATABASE="$DB_NAME" PGUSER="$DB_USER"
export PGSSLMODE="$DB_SSLMODE" PGSSLROOTCERT=/etc/db-trust/ca.crt PGCONNECT_TIMEOUT=10
export PGSSLCERT=/etc/db-client/tls.crt PGSSLKEY=/etc/db-client/tls.key
result=$(psql -X -w -At -c 'SELECT current_user')
test "$result" = "$DB_USER"
`}
	container.Env = slices.DeleteFunc(container.Env, func(env corev1.EnvVar) bool { return env.Name == "DB_PASSWORD" })
	mode := int32(0o600)
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: "client", VolumeSource: corev1.VolumeSource{
		Secret: &corev1.SecretVolumeSource{SecretName: cert.Name, DefaultMode: &mode, Items: []corev1.KeyToPath{
			{Key: postgres.SecretKeyTLSCert, Path: postgres.SecretKeyTLSCert},
			{Key: postgres.SecretKeyTLSKey, Path: postgres.SecretKeyTLSKey},
		}},
	}})
	container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
		Name: "client", MountPath: "/etc/db-client", ReadOnly: true,
	})
	return pod
}

func verifyInternalClientCARotation(t *testing.T, ctx context.Context, cli client.Client, restCfg *rest.Config,
	provider, operatorNamespace, image string, first, second *corev1.Secret, foreignName string,
) {
	t.Helper()
	g := NewWithT(t)
	key := client.ObjectKey{Namespace: operatorNamespace, Name: dbcontroller.InternalClientCAIssuerName(provider) + "-key"}
	signer := &corev1.Secret{}
	g.Expect(cli.Get(ctx, key, signer)).To(Succeed())
	now := time.Now()
	replacement := selfSignedClientCredential(t, &x509.Certificate{
		SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: key.Name},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour),
		BasicConstraintsValid: true, IsCA: true, MaxPathLenZero: true,
		KeyUsage: x509.KeyUsageCertSign,
	})
	before := signer.DeepCopy()
	signer.Data = replacement
	g.Expect(cli.Patch(ctx, signer, client.MergeFrom(before))).To(Succeed())

	ca := replacement[corev1.TLSCertKey]
	trustKey := client.ObjectKey{Namespace: operatorNamespace, Name: dbcontroller.InternalClientAuthConfigMapName(provider)}
	rotated := &corev1.Secret{}
	// The provider can observe the signing Secret and updated claims on separate polls.
	g.Eventually(func(g Gomega) {
		for _, previous := range []*corev1.Secret{first, second} {
			fresh := &corev1.Secret{}
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(previous), fresh)).To(Succeed())
			g.Expect(fresh.UID).To(Equal(previous.UID))
			g.Expect(bytes.Equal(fresh.Data[postgres.SecretKeyTLSCert], previous.Data[postgres.SecretKeyTLSCert])).To(BeFalse())
			g.Expect(dbcontroller.ValidateClientCertificatePair(fresh.Data[postgres.SecretKeyTLSCert], fresh.Data[postgres.SecretKeyTLSKey],
				string(previous.Data[postgres.SecretKeyUser]), ca)).To(Succeed())
		}
		trust := &corev1.ConfigMap{}
		g.Expect(cli.Get(ctx, trustKey, trust)).To(Succeed())
		g.Expect(trust.Data[postgres.SecretKeyCA]).To(Equal(string(ca)))
		sts := &appsv1.StatefulSet{}
		g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: provider}, sts)).To(Succeed())
		g.Expect(pginstance.ClientAuthRolloutReady(sts, pginstance.ClientAuthFromConfigMap(trust).ConfigHash)).To(BeTrue())
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(first), rotated)).To(Succeed())
	}).WithTimeout(7 * time.Minute).WithPolling(time.Second).Should(Succeed())
	runPod(t, ctx, cli, restCfg, certificateLoginPod(rotated, second.Name, foreignName, image))
}

func provisionInternalCertificateClaim(
	t *testing.T, ctx context.Context, cli client.Client, providerName, namespace string,
) *corev1.Secret {
	t.Helper()
	_, secret := createProvisionedInternalCertificateClaim(t, ctx, cli, providerName, namespace)
	return secret
}

func createProvisionedInternalCertificateClaim(
	t *testing.T, ctx context.Context, cli client.Client, providerName, namespace string,
) (*infraApi.DatabaseClaim, *corev1.Secret) {
	t.Helper()
	g := NewWithT(t)
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, GenerateName: "cert-login-"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: providerName},
			Auth:     &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
	}
	g.Expect(cli.Create(ctx, claim)).To(Succeed())
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := cli.Delete(cleanupCtx, claim, client.Preconditions{UID: &claim.UID}); client.IgnoreNotFound(err) != nil {
			t.Errorf("deleting certificate claim: %v", err)
		}
	})
	secret := &corev1.Secret{}
	g.Eventually(func(g Gomega) {
		current := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), current)).To(Succeed())
		ready := conditions.FindStatusCondition(current, dbcontroller.ConditionProvisioned)
		g.Expect(ready).NotTo(BeNil())
		g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "%s", ready.Message)
		*claim = *current
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), secret)).To(Succeed())
	}).WithTimeout(3 * time.Minute).Should(Succeed())
	g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeyPassword))
	g.Expect(string(secret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))
	return claim, secret
}

// verifyClientCertificateRetainCleanup deletes a provisioned ClientCertificate
// claim and proves access is removed while Retain keeps the table.
func verifyClientCertificateRetainCleanup(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	restCfg *rest.Config,
	claim *infraApi.DatabaseClaim,
	claimSecret *corev1.Secret,
	adminNamespace, adminSecretName, operatorNamespace, image string,
	adminUsesCA bool,
) {
	t.Helper()
	g := NewWithT(t)

	role := string(claimSecret.Data[postgres.SecretKeyUser])
	database := string(claimSecret.Data[postgres.SecretKeyDatabase])
	g.Expect(role).NotTo(BeEmpty())
	g.Expect(database).NotTo(BeEmpty())

	adminSecret := &corev1.Secret{}
	g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: adminNamespace, Name: adminSecretName}, adminSecret)).To(Succeed())
	adminSSLMode := string(adminSecret.Data[postgres.SecretKeySSLMode])
	if adminSSLMode == "" {
		adminSSLMode = postgres.SSLModeVerifyFull
	}
	createAdminContractTable(t, ctx, cli, restCfg, adminNamespace, adminSecretName,
		database, role, adminSSLMode, image, adminUsesCA)
	runCertConsumer(t, ctx, cli, restCfg, claimSecret.Namespace, claimSecret.Name, image)

	retained := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: "retained-client-cert-",
			Namespace:    claimSecret.Namespace,
		},
		Type: claimSecret.Type,
		Data: maps.Clone(claimSecret.Data),
	}
	g.Expect(cli.Create(ctx, retained)).To(Succeed())
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		_ = cli.Delete(cleanupCtx, retained)
	})

	certificateName := dbcontroller.ClientCertificateName(claim.UID)
	g.Expect(cli.Delete(ctx, claim, client.Preconditions{UID: &claim.UID})).To(Succeed())
	g.Eventually(func(g Gomega) {
		current := &infraApi.DatabaseClaim{}
		err := cli.Get(ctx, client.ObjectKeyFromObject(claim), current)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "claim still exists: %v", err)
	}).WithTimeout(2 * time.Minute).Should(Succeed())

	g.Eventually(func(g Gomega) {
		secret := &corev1.Secret{}
		err := cli.Get(ctx, client.ObjectKeyFromObject(claimSecret), secret)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "claim Secret still exists: %v", err)
	}).WithTimeout(time.Minute).Should(Succeed())

	issued := &unstructured.Unstructured{}
	issued.SetGroupVersionKind(gvk.CertManagerCertificate)
	g.Eventually(func(g Gomega) {
		err := cli.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: certificateName}, issued)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "Certificate still exists: %v", err)
	}).WithTimeout(time.Minute).Should(Succeed())
	issuance := &corev1.Secret{}
	g.Eventually(func(g Gomega) {
		err := cli.Get(ctx, client.ObjectKey{Namespace: operatorNamespace, Name: certificateName}, issuance)
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "issuance Secret still exists: %v", err)
	}).WithTimeout(time.Minute).Should(Succeed())

	runPod(t, ctx, cli, restCfg, adminSQLPod(adminNamespace, adminSecretName, image, adminUsesCA, `
export PGPASSWORD="$DB_PASSWORD" PGSSLMODE="$DB_SSLMODE"
if [ -n "${DB_SSLMODE:-}" ] && [ "$DB_SSLMODE" != "disable" ]; then
  export PGSSLROOTCERT=/etc/db-trust/ca.crt
fi
role_sql=$(printf "%s" "$CLAIM_ROLE" | sed "s/'/''/g")
result=$(psql -X -w -At -h "$DB_HOST" -p "$DB_PORT" -U "$DB_USER" -d "$DB_NAME" \
  -c "SELECT CASE WHEN EXISTS (SELECT 1 FROM pg_roles WHERE rolname = '${role_sql}') THEN 'present' ELSE 'absent' END")
test "$result" = "absent"
`, map[string]string{
		"DB_NAME":    database,
		"DB_SSLMODE": adminSSLMode,
		"CLAIM_ROLE": role,
	}))

	runPod(t, ctx, cli, restCfg, retainedCertificateRejectPod(retained, image))

	runPod(t, ctx, cli, restCfg, adminSQLPod(adminNamespace, adminSecretName, image, adminUsesCA, `
export PGPASSWORD="$DB_PASSWORD" PGSSLMODE="$DB_SSLMODE"
if [ -n "${DB_SSLMODE:-}" ] && [ "$DB_SSLMODE" != "disable" ]; then
  export PGSSLROOTCERT=/etc/db-trust/ca.crt
fi
result=$(psql -X -w -At -h "$DB_HOST" -p "$DB_PORT" -U "$DB_USER" -d "$DB_NAME" -c "SELECT value FROM public.claim_contract_test WHERE value = 42 LIMIT 1")
test "$result" = "42"
`, map[string]string{
		"DB_NAME":    database,
		"DB_SSLMODE": adminSSLMode,
	}))
}

func retainedCertificateRejectPod(cert *corev1.Secret, image string) *corev1.Pod {
	pod := certConsumerPod(cert.Namespace, cert.Name, image, retainedCertificateRejectScript)
	pod.Name = ""
	pod.GenerateName = "reject-retained-certificate-"
	return pod
}

const retainedCertificateRejectScript = `
set -eu
escape_conninfo() {
    printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e "s/'/\\\\'/g"
}
connection="host='$(escape_conninfo "$DB_HOST")'"
connection="$connection port='$(escape_conninfo "$DB_PORT")'"
connection="$connection user='$(escape_conninfo "$DB_USER")'"
connection="$connection dbname='$(escape_conninfo "$DB_NAME")'"
connection="$connection sslmode='verify-full'"
connection="$connection sslrootcert='/etc/db-trust/ca.crt'"
connection="$connection sslcert='/etc/db-trust/tls.crt'"
connection="$connection sslkey='/etc/db-trust/tls.key'"
set +e
err=$(psql -X -qAt -v ON_ERROR_STOP=1 "$connection" -c 'SELECT 1' 2>&1)
status=$?
set -e
test "$status" -ne 0
printf '%s\n' "$err"
`

func adminSQLPod(
	namespace, secretName, image string,
	withCA bool,
	script string,
	env map[string]string,
) *corev1.Pod {
	pod := consumerPod(namespace, secretName, image, withCA)
	pod.Name = ""
	pod.GenerateName = "admin-sql-"
	pod.Spec.Containers[0].Command = []string{consumerShell, shellExitOnError, script}
	for name, value := range env {
		found := false
		for i := range pod.Spec.Containers[0].Env {
			if pod.Spec.Containers[0].Env[i].Name == name {
				pod.Spec.Containers[0].Env[i].Value = value
				pod.Spec.Containers[0].Env[i].ValueFrom = nil
				found = true
				break
			}
		}
		if !found {
			pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{Name: name, Value: value})
		}
	}
	return pod
}

func certificateLoginPod(cert *corev1.Secret, otherSecret, foreignSecret, image string) *corev1.Pod {
	pod := consumerPod(cert.Namespace, cert.Name, image, true)
	pod.Name = ""
	pod.GenerateName = "verify-certificate-login-"
	container := &pod.Spec.Containers[0]
	container.Command = []string{consumerShell, shellExitOnError, certificateLoginScript}
	container.Env = slices.DeleteFunc(container.Env, func(env corev1.EnvVar) bool { return env.Name == "DB_PASSWORD" })
	container.Env = append(container.Env, corev1.EnvVar{
		Name: "OTHER_DB_USER", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: otherSecret}, Key: postgres.SecretKeyUser,
		}},
	})
	for name, secretName := range map[string]string{"client": cert.Name, "foreign": foreignSecret} {
		mode := int32(0o600)
		pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{Name: name, VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{SecretName: secretName, DefaultMode: &mode, Items: []corev1.KeyToPath{
				{Key: postgres.SecretKeyTLSCert, Path: postgres.SecretKeyTLSCert},
				{Key: postgres.SecretKeyTLSKey, Path: postgres.SecretKeyTLSKey},
			}},
		}})
		container.VolumeMounts = append(container.VolumeMounts, corev1.VolumeMount{
			Name: name, MountPath: "/etc/db-" + name, ReadOnly: true,
		})
	}
	return pod
}

const certificateLoginScript = `
export PGHOST="$DB_HOST" PGPORT="$DB_PORT" PGDATABASE="$DB_NAME" PGUSER="$DB_USER"
export PGSSLMODE="$DB_SSLMODE" PGSSLROOTCERT=/etc/db-trust/ca.crt PGCONNECT_TIMEOUT=10
export PGSSLCERT=/etc/db-client/tls.crt PGSSLKEY=/etc/db-client/tls.key
result=$(psql -X -w -At -c 'SELECT current_user')
test "$result" = "$DB_USER"

reject_login() {
    expected=$1
    shift
    if output=$(psql -X -w -At "$@" -c 'SELECT current_user' 2>&1); then
        echo 'PostgreSQL accepted invalid credentials' >&2
        return 1
    fi
    printf '%s\n' "$output"
    printf '%s\n' "$output" | grep -Eq "$expected"
}

reject_login 'certificate authentication failed' -U "$OTHER_DB_USER"
PGSSLCERT=/etc/db-foreign/tls.crt PGSSLKEY=/etc/db-foreign/tls.key \
    reject_login 'unknown ca|certificate verify failed|valid client certificate|bad certificate'
unset PGSSLCERT PGSSLKEY
reject_login 'valid client certificate'
`

// A self-signed leaf has the correct role identity and usage but chains to an
// issuer PostgreSQL has never been configured to trust.
func untrustedClientCertificate(t *testing.T, namespace, role string) *corev1.Secret {
	t.Helper()
	now := time.Now()
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: role},
		NotBefore:    now.Add(-time.Minute),
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, GenerateName: "untrusted-client-"},
		Type:       corev1.SecretTypeTLS,
		Data:       selfSignedClientCredential(t, leaf),
	}
}

func selfSignedClientCredential(t *testing.T, template *x509.Certificate) map[string][]byte {
	t.Helper()
	g := NewWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	cert, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	g.Expect(err).NotTo(HaveOccurred())
	privateKey, err := x509.MarshalPKCS8PrivateKey(key)
	g.Expect(err).NotTo(HaveOccurred())
	return map[string][]byte{
		corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}),
		corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey}),
	}
}
