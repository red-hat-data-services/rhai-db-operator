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
	"context"
	"os"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	infraapi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	dbcontroller "github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	modulemanager "github.com/opendatahub-io/opendatahub-db-operator/pkg/manager"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
	"github.com/opendatahub-io/opendatahub-db-operator/test/support"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const externalClientCASecretName = "external-postgres-client-ca"

// TestExternalClientCertificateClaimLifecycle proves AT1 (cert claim query),
// CN mapping via wrong-role reject, and AT3 (password claim coexistence) on
// the TLS External fixture from setup-external-postgres.sh.
func TestExternalClientCertificateClaimLifecycle(t *testing.T) {
	requireCertManagerPresent(t)
	adminNamespace, adminName := requireExternalAdminSecret(t,
		"ODH_E2E_EXTERNAL_ADMIN_SECRET_NAMESPACE",
		"ODH_E2E_EXTERNAL_ADMIN_SECRET_NAME",
	)
	operatorNamespace := os.Getenv("ODH_E2E_NAMESPACE")
	if operatorNamespace == "" {
		t.Fatal("ODH_E2E_NAMESPACE must name the operator namespace")
	}

	g := NewWithT(t)
	restCfg, err := ctrl.GetConfig()
	g.Expect(err).NotTo(HaveOccurred())
	scheme, err := modulemanager.NewScheme()
	g.Expect(err).NotTo(HaveOccurred())
	cli, err := client.New(restCfg, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Minute)
	t.Cleanup(cancel)

	ensureOperandCRDs(t, ctx, cli)

	adminSecret := &corev1.Secret{}
	g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: adminNamespace, Name: adminName}, adminSecret)).To(Succeed())
	for _, key := range []string{
		postgres.SecretKeyHost, postgres.SecretKeyPort, postgres.SecretKeyUser,
		postgres.SecretKeyPassword, postgres.SecretKeyDatabase, postgres.SecretKeyCA,
	} {
		g.Expect(adminSecret.Data[key]).NotTo(BeEmpty(), "external admin Secret needs %q", key)
	}
	g.Expect(string(adminSecret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))

	issuerName := "e2e-external-client-ca"
	ensureExternalClientCAIssuer(t, ctx, cli, adminNamespace, operatorNamespace, issuerName)

	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "odh-db-cert-"}}
	g.Expect(cli.Create(ctx, namespace)).To(Succeed())
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), time.Minute)
		defer done()
		if err := support.DeleteNamespace(cleanupCtx, cli, namespace.Name, namespace.UID); err != nil {
			t.Errorf("cleaning consumer namespace: %v", err)
		}
	})

	provider := &infraapi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "odh-db-e2e-ext-cert-"},
		Spec: infraapi.DatabaseProviderSpec{
			Type: infraapi.ProviderTypeExternal,
			External: &infraapi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Namespace: adminNamespace, Name: adminName},
				ClientAuth: &infraapi.ExternalProviderClientAuthSpec{
					IssuerRef: infraapi.CertManagerIssuerRef{Name: issuerName},
				},
			},
		},
	}
	g.Expect(cli.Create(ctx, provider)).To(Succeed())
	t.Cleanup(func() {
		deleteProviderAfterClaimsGone(t, cli, provider, namespace.Name)
	})
	g.Eventually(func(g Gomega) {
		current := &infraapi.DatabaseProvider{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(provider), current)).To(Succeed())
		condition := conditions.FindStatusCondition(current, "Reachable")
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%s", condition.Message)
	}).WithTimeout(2*time.Minute).Should(Succeed(), "external provider did not become reachable")

	certA := createClientCertificateClaim(t, ctx, cli, namespace.Name, "connection-cert", provider.Name)
	certB := createClientCertificateClaim(t, ctx, cli, namespace.Name, "connection-other", provider.Name)
	passwordClaim := &infraapi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "connection-password", Namespace: namespace.Name},
		Spec: infraapi.DatabaseClaimSpec{
			Provider: infraapi.ProviderRef{Name: provider.Name},
			Access:   infraapi.AccessModeReadWrite,
		},
	}
	g.Expect(cli.Create(ctx, passwordClaim)).To(Succeed())
	t.Cleanup(func() {
		deleteDatabaseClaimAndWait(t, cli, passwordClaim)
	})

	waitClaimProvisioned(t, ctx, cli, certA)
	waitClaimProvisioned(t, ctx, cli, certB)
	waitClaimProvisioned(t, ctx, cli, passwordClaim)

	certASecret := waitClaimSecret(t, ctx, cli, namespace.Name, certA.Name)
	for _, key := range []string{
		postgres.SecretKeyHost, postgres.SecretKeyPort, postgres.SecretKeyUser,
		postgres.SecretKeyDatabase, postgres.SecretKeyCA,
		postgres.SecretKeyTLSCert, postgres.SecretKeyTLSKey,
	} {
		g.Expect(certASecret.Data[key]).NotTo(BeEmpty(), "cert claim Secret needs %q", key)
	}
	_, hasPassword := certASecret.Data[postgres.SecretKeyPassword]
	g.Expect(hasPassword).To(BeFalse(), "cert claim Secret must omit password")
	g.Expect(string(certASecret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(certA), certA)).To(Succeed())
	g.Expect(string(certASecret.Data[postgres.SecretKeyUser])).To(Equal(
		dbcontroller.RoleNameForClientCertificate(certA.UID)))

	passwordSecret := waitClaimSecret(t, ctx, cli, namespace.Name, passwordClaim.Name)
	g.Expect(passwordSecret.Data[postgres.SecretKeyPassword]).NotTo(BeEmpty())

	image := envOrDefault("ODH_E2E_CONSUMER_IMAGE", "postgres:16")
	createAdminContractTable(t, ctx, cli, restCfg, adminNamespace, adminName,
		string(certASecret.Data[postgres.SecretKeyDatabase]),
		string(certASecret.Data[postgres.SecretKeyUser]),
		string(adminSecret.Data[postgres.SecretKeySSLMode]), image, true)
	runCertConsumer(t, ctx, cli, restCfg, namespace.Name, certA.Name, image)

	runCertWrongRoleConsumer(t, ctx, cli, restCfg, namespace.Name, certA.Name, certB.Name, image)

	createAdminContractTable(t, ctx, cli, restCfg, adminNamespace, adminName,
		string(passwordSecret.Data[postgres.SecretKeyDatabase]),
		string(passwordSecret.Data[postgres.SecretKeyUser]),
		string(adminSecret.Data[postgres.SecretKeySSLMode]), image, true)
	runConsumer(t, ctx, cli, restCfg, namespace.Name, passwordClaim.Name, image, true)
}

func TestClientCertificateForcedRenewal(t *testing.T) {
	requireCertManagerPresent(t)
	adminNamespace, adminName := requireExternalAdminSecret(t,
		"ODH_E2E_EXTERNAL_ADMIN_SECRET_NAMESPACE",
		"ODH_E2E_EXTERNAL_ADMIN_SECRET_NAME",
	)
	operatorNamespace := os.Getenv("ODH_E2E_NAMESPACE")
	if operatorNamespace == "" {
		t.Fatal("ODH_E2E_NAMESPACE must name the operator namespace")
	}

	g := NewWithT(t)
	restCfg, err := ctrl.GetConfig()
	g.Expect(err).NotTo(HaveOccurred())
	scheme, err := modulemanager.NewScheme()
	g.Expect(err).NotTo(HaveOccurred())
	cli, err := client.New(restCfg, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Minute)
	t.Cleanup(cancel)

	ensureOperandCRDs(t, ctx, cli)

	adminSecret := &corev1.Secret{}
	g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: adminNamespace, Name: adminName}, adminSecret)).To(Succeed())
	g.Expect(adminSecret.Data[postgres.SecretKeyCA]).NotTo(BeEmpty())

	issuerName := "e2e-forced-renewal-client-ca"
	ensureExternalClientCAIssuer(t, ctx, cli, adminNamespace, operatorNamespace, issuerName)

	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "odh-db-renew-"}}
	g.Expect(cli.Create(ctx, namespace)).To(Succeed())
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), time.Minute)
		defer done()
		if err := support.DeleteNamespace(cleanupCtx, cli, namespace.Name, namespace.UID); err != nil {
			t.Errorf("cleaning consumer namespace: %v", err)
		}
	})

	provider := &infraapi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "odh-db-e2e-renew-"},
		Spec: infraapi.DatabaseProviderSpec{
			Type: infraapi.ProviderTypeExternal,
			External: &infraapi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Namespace: adminNamespace, Name: adminName},
				ClientAuth: &infraapi.ExternalProviderClientAuthSpec{
					IssuerRef: infraapi.CertManagerIssuerRef{Name: issuerName},
				},
			},
		},
	}
	g.Expect(cli.Create(ctx, provider)).To(Succeed())
	t.Cleanup(func() {
		deleteProviderAfterClaimsGone(t, cli, provider, namespace.Name)
	})
	g.Eventually(func(g Gomega) {
		current := &infraapi.DatabaseProvider{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(provider), current)).To(Succeed())
		condition := conditions.FindStatusCondition(current, "Reachable")
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%s", condition.Message)
	}).WithTimeout(90*time.Second).Should(Succeed(), "external provider did not become reachable")

	claim := createClientCertificateClaim(t, ctx, cli, namespace.Name, "renew-cert", provider.Name)
	waitClaimProvisioned(t, ctx, cli, claim)
	secret := waitClaimSecret(t, ctx, cli, namespace.Name, claim.Name)
	g.Expect(secret.Data[postgres.SecretKeyTLSCert]).NotTo(BeEmpty())
	g.Expect(secret.Data[postgres.SecretKeyTLSKey]).NotTo(BeEmpty())
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), claim)).To(Succeed())
	g.Expect(string(secret.Data[postgres.SecretKeyUser])).To(Equal(
		dbcontroller.RoleNameForClientCertificate(claim.UID)))

	image := envOrDefault("ODH_E2E_CONSUMER_IMAGE", "postgres:16")
	verifyForcedClientCertificateRenewal(t, ctx, cli, restCfg, operatorNamespace, secret, image)
}

func TestClientCertificateRetainCleanup(t *testing.T) {
	requireCertManagerPresent(t)
	adminNamespace, adminName := requireExternalAdminSecret(t,
		"ODH_E2E_EXTERNAL_ADMIN_SECRET_NAMESPACE",
		"ODH_E2E_EXTERNAL_ADMIN_SECRET_NAME",
	)
	operatorNamespace := os.Getenv("ODH_E2E_NAMESPACE")
	if operatorNamespace == "" {
		t.Fatal("ODH_E2E_NAMESPACE must name the operator namespace")
	}

	g := NewWithT(t)
	restCfg, err := ctrl.GetConfig()
	g.Expect(err).NotTo(HaveOccurred())
	scheme, err := modulemanager.NewScheme()
	g.Expect(err).NotTo(HaveOccurred())
	cli, err := client.New(restCfg, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Minute)
	t.Cleanup(cancel)

	ensureOperandCRDs(t, ctx, cli)

	adminSecret := &corev1.Secret{}
	g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: adminNamespace, Name: adminName}, adminSecret)).To(Succeed())
	g.Expect(adminSecret.Data[postgres.SecretKeyCA]).NotTo(BeEmpty())

	issuerName := "e2e-retain-cleanup-client-ca"
	ensureExternalClientCAIssuer(t, ctx, cli, adminNamespace, operatorNamespace, issuerName)

	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "odh-db-retain-"}}
	g.Expect(cli.Create(ctx, namespace)).To(Succeed())
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), time.Minute)
		defer done()
		if err := support.DeleteNamespace(cleanupCtx, cli, namespace.Name, namespace.UID); err != nil {
			t.Errorf("cleaning consumer namespace: %v", err)
		}
	})

	provider := &infraapi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "odh-db-e2e-retain-"},
		Spec: infraapi.DatabaseProviderSpec{
			Type: infraapi.ProviderTypeExternal,
			External: &infraapi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Namespace: adminNamespace, Name: adminName},
				ClientAuth: &infraapi.ExternalProviderClientAuthSpec{
					IssuerRef: infraapi.CertManagerIssuerRef{Name: issuerName},
				},
			},
		},
	}
	g.Expect(cli.Create(ctx, provider)).To(Succeed())
	t.Cleanup(func() {
		deleteProviderAfterClaimsGone(t, cli, provider, namespace.Name)
	})
	g.Eventually(func(g Gomega) {
		current := &infraapi.DatabaseProvider{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(provider), current)).To(Succeed())
		condition := conditions.FindStatusCondition(current, "Reachable")
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%s", condition.Message)
	}).WithTimeout(90*time.Second).Should(Succeed(), "external provider did not become reachable")

	claim := createClientCertificateClaim(t, ctx, cli, namespace.Name, "retain-cert", provider.Name)
	waitClaimProvisioned(t, ctx, cli, claim)
	secret := waitClaimSecret(t, ctx, cli, namespace.Name, claim.Name)
	image := envOrDefault("ODH_E2E_CONSUMER_IMAGE", "postgres:16")
	verifyClientCertificateRetainCleanup(t, ctx, cli, restCfg, claim, secret,
		adminNamespace, adminName, operatorNamespace, image, true)
}

// TestExternalClientCertificateMissingAdminCA proves AT2 on Kind: a
// ClientCertificate claim against the plaintext External admin Secret (no
// ca.crt) stays Provisioned=False with ClientCertificateTLSNotReady.
func TestExternalClientCertificateMissingAdminCA(t *testing.T) {
	requireCertManagerPresent(t)
	adminNamespace, adminName := requireExternalAdminSecret(t,
		"ODH_E2E_EXTERNAL_PLAINTEXT_ADMIN_SECRET_NAMESPACE",
		"ODH_E2E_EXTERNAL_PLAINTEXT_ADMIN_SECRET_NAME",
	)
	operatorNamespace := os.Getenv("ODH_E2E_NAMESPACE")
	if operatorNamespace == "" {
		t.Fatal("ODH_E2E_NAMESPACE must name the operator namespace")
	}
	tlsAdminNamespace, _ := requireExternalAdminSecret(t,
		"ODH_E2E_EXTERNAL_ADMIN_SECRET_NAMESPACE",
		"ODH_E2E_EXTERNAL_ADMIN_SECRET_NAME",
	)

	g := NewWithT(t)
	restCfg, err := ctrl.GetConfig()
	g.Expect(err).NotTo(HaveOccurred())
	scheme, err := modulemanager.NewScheme()
	g.Expect(err).NotTo(HaveOccurred())
	cli, err := client.New(restCfg, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Minute)
	t.Cleanup(cancel)

	ensureOperandCRDs(t, ctx, cli)

	adminSecret := &corev1.Secret{}
	g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: adminNamespace, Name: adminName}, adminSecret)).To(Succeed())
	g.Expect(adminSecret.Data[postgres.SecretKeyCA]).To(BeEmpty(),
		"plaintext External admin Secret must omit ca.crt")

	issuerName := "e2e-external-client-ca-missing-ca"
	ensureExternalClientCAIssuer(t, ctx, cli, tlsAdminNamespace, operatorNamespace, issuerName)

	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{GenerateName: "odh-db-cert-noca-"}}
	g.Expect(cli.Create(ctx, namespace)).To(Succeed())
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), time.Minute)
		defer done()
		if err := support.DeleteNamespace(cleanupCtx, cli, namespace.Name, namespace.UID); err != nil {
			t.Errorf("cleaning consumer namespace: %v", err)
		}
	})

	provider := &infraapi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{GenerateName: "odh-db-e2e-ext-noca-"},
		Spec: infraapi.DatabaseProviderSpec{
			Type: infraapi.ProviderTypeExternal,
			External: &infraapi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Namespace: adminNamespace, Name: adminName},
				ClientAuth: &infraapi.ExternalProviderClientAuthSpec{
					IssuerRef: infraapi.CertManagerIssuerRef{Name: issuerName},
				},
			},
		},
	}
	g.Expect(cli.Create(ctx, provider)).To(Succeed())
	t.Cleanup(func() {
		deleteProviderAfterClaimsGone(t, cli, provider, namespace.Name)
	})
	g.Eventually(func(g Gomega) {
		current := &infraapi.DatabaseProvider{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(provider), current)).To(Succeed())
		condition := conditions.FindStatusCondition(current, "Reachable")
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%s", condition.Message)
	}).WithTimeout(2*time.Minute).Should(Succeed(), "external provider did not become reachable")

	claim := createClientCertificateClaim(t, ctx, cli, namespace.Name, "missing-ca", provider.Name)
	g.Eventually(func(g Gomega) {
		current := &infraapi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), current)).To(Succeed())
		provisioned := conditions.FindStatusCondition(current, "Provisioned")
		g.Expect(provisioned).NotTo(BeNil())
		g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse), "%s", provisioned.Message)
		g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonClientCertificateTLSNotReady), "%s", provisioned.Message)
	}).WithTimeout(2*time.Minute).Should(Succeed(),
		"missing admin ca.crt must stay Provisioned=False with ClientCertificateTLSNotReady")
}

func requireCertManagerPresent(t *testing.T) {
	t.Helper()
	profile := os.Getenv("ODH_E2E_CERT_MANAGER_PROFILE")
	if profile == "" {
		t.Skip("set ODH_E2E_CERT_MANAGER_PROFILE to present or absent")
	}
	if profile == certManagerProfileAbsent {
		t.Skip("ClientCertificate e2e requires E2E_CERT_MANAGER_PROFILE=present")
	}
	if profile != certManagerProfilePresent {
		t.Fatalf("unknown cert-manager profile %q", profile)
	}
}

func ensureExternalClientCAIssuer(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	sourceNamespace, operatorNamespace, issuerName string,
) {
	t.Helper()
	g := NewWithT(t)

	source := &corev1.Secret{}
	g.Expect(cli.Get(ctx, client.ObjectKey{
		Namespace: sourceNamespace,
		Name:      externalClientCASecretName,
	}, source)).To(Succeed(),
		"setup-external-postgres.sh must create %s/%s", sourceNamespace, externalClientCASecretName)
	g.Expect(source.Data[postgres.SecretKeyTLSCert]).NotTo(BeEmpty())
	g.Expect(source.Data[postgres.SecretKeyTLSKey]).NotTo(BeEmpty())

	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      issuerName,
			Namespace: operatorNamespace,
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: append([]byte(nil), source.Data[postgres.SecretKeyTLSCert]...),
			postgres.SecretKeyTLSKey:  append([]byte(nil), source.Data[postgres.SecretKeyTLSKey]...),
		},
	}
	err := cli.Create(ctx, caSecret)
	if apierrors.IsAlreadyExists(err) {
		existing := &corev1.Secret{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(caSecret), existing)).To(Succeed())
		existing.Data = caSecret.Data
		existing.Type = corev1.SecretTypeTLS
		g.Expect(cli.Update(ctx, existing)).To(Succeed())
		caSecret = existing
	} else {
		g.Expect(err).NotTo(HaveOccurred())
	}
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		err := cli.Delete(cleanupCtx, caSecret, client.Preconditions{UID: &caSecret.UID})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			t.Errorf("cleaning client CA Secret: %v", err)
		}
	})

	issuer := &unstructured.Unstructured{Object: map[string]any{}}
	issuer.SetGroupVersionKind(gvk.CertManagerIssuer)
	issuer.SetName(issuerName)
	issuer.SetNamespace(operatorNamespace)
	g.Expect(unstructured.SetNestedMap(issuer.Object, map[string]any{
		"ca": map[string]any{"secretName": issuerName},
	}, "spec")).To(Succeed())
	err = cli.Create(ctx, issuer)
	if apierrors.IsAlreadyExists(err) {
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(issuer), issuer)).To(Succeed())
	} else {
		g.Expect(err).NotTo(HaveOccurred())
	}
	issuerUID := issuer.GetUID()
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		err := cli.Delete(cleanupCtx, issuer, client.Preconditions{UID: &issuerUID})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			t.Errorf("cleaning client CA Issuer: %v", err)
		}
	})

	g.Eventually(func(g Gomega) {
		current := &unstructured.Unstructured{}
		current.SetGroupVersionKind(gvk.CertManagerIssuer)
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(issuer), current)).To(Succeed())
		conds, found, err := unstructured.NestedSlice(current.Object, "status", "conditions")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(found).To(BeTrue(), "Issuer has no status.conditions yet")
		ready := false
		for _, raw := range conds {
			cond, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			if cond["type"] == "Ready" && cond["status"] == "True" {
				ready = true
			}
		}
		g.Expect(ready).To(BeTrue(), "Issuer %s/%s is not Ready", operatorNamespace, issuerName)
	}).WithTimeout(2*time.Minute).Should(Succeed(), "client CA Issuer did not become Ready")
}

func createClientCertificateClaim(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	namespace, name, providerName string,
) *infraapi.DatabaseClaim {
	t.Helper()
	g := NewWithT(t)
	claim := &infraapi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: infraapi.DatabaseClaimSpec{
			Provider: infraapi.ProviderRef{Name: providerName},
			Access:   infraapi.AccessModeReadWrite,
			Auth: &infraapi.DatabaseClaimAuthSpec{
				Method: infraapi.DatabaseClaimAuthClientCertificate,
			},
		},
	}
	g.Expect(cli.Create(ctx, claim)).To(Succeed())
	t.Cleanup(func() {
		deleteDatabaseClaimAndWait(t, cli, claim)
	})
	return claim
}

// deleteDatabaseClaimAndWait submits Delete and waits until the claim is gone
// so DropRole can finish while the provider still exists.
func deleteDatabaseClaimAndWait(t *testing.T, cli client.Client, claim *infraapi.DatabaseClaim) {
	t.Helper()
	cleanupCtx, done := context.WithTimeout(context.Background(), 3*time.Minute)
	defer done()
	err := cli.Delete(cleanupCtx, claim, client.Preconditions{UID: &claim.UID})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		t.Errorf("cleaning database claim %s: %v", claim.Name, err)
		return
	}
	NewWithT(t).Eventually(func(g Gomega) {
		current := &infraapi.DatabaseClaim{}
		getErr := cli.Get(cleanupCtx, client.ObjectKeyFromObject(claim), current)
		g.Expect(apierrors.IsNotFound(getErr)).To(BeTrue(), "claim %s still exists: %v", claim.Name, getErr)
	}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())
}

// deleteProviderAfterClaimsGone waits for every DatabaseClaim in claimNamespace
// to disappear before deleting the provider, so a late provider Delete cannot
// skip DropRole on a still-finalizing claim.
func deleteProviderAfterClaimsGone(
	t *testing.T,
	cli client.Client,
	provider *infraapi.DatabaseProvider,
	claimNamespace string,
) {
	t.Helper()
	cleanupCtx, done := context.WithTimeout(context.Background(), 3*time.Minute)
	defer done()
	NewWithT(t).Eventually(func(g Gomega) {
		list := &infraapi.DatabaseClaimList{}
		g.Expect(cli.List(cleanupCtx, list, client.InNamespace(claimNamespace))).To(Succeed())
		g.Expect(list.Items).To(BeEmpty(), "claims still present in %s", claimNamespace)
	}).WithTimeout(2 * time.Minute).WithPolling(2 * time.Second).Should(Succeed())

	err := cli.Delete(cleanupCtx, provider, client.Preconditions{UID: &provider.UID})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		t.Errorf("cleaning external provider: %v", err)
	}
}

func waitClaimProvisioned(t *testing.T, ctx context.Context, cli client.Client, claim *infraapi.DatabaseClaim) {
	t.Helper()
	g := NewWithT(t)
	g.Eventually(func(g Gomega) {
		current := &infraapi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), current)).To(Succeed())
		condition := conditions.FindStatusCondition(current, "Provisioned")
		g.Expect(condition).NotTo(BeNil())
		g.Expect(condition.Status).To(Equal(metav1.ConditionTrue), "%s", condition.Message)
		g.Expect(current.Status.Connection.SecretRef.Name).To(Equal(claim.Name))
		*claim = *current
	}).WithTimeout(3*time.Minute).Should(Succeed(), "database claim %s did not provision", claim.Name)
}

func waitClaimSecret(t *testing.T, ctx context.Context, cli client.Client, namespace, name string) *corev1.Secret {
	t.Helper()
	g := NewWithT(t)
	secret := &corev1.Secret{}
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, secret)).To(Succeed())
	}).WithTimeout(time.Minute).Should(Succeed())
	return secret
}
