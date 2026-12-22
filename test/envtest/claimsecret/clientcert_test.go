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

package claimsecret

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"maps"
	"math/big"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	fwapi "github.com/opendatahub-io/odh-platform-utilities/framework/api"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	moduleconfig "github.com/opendatahub-io/opendatahub-db-operator/pkg/config"
	dbcontroller "github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	pginstance "github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres/instance"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
	resourcelabels "github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/labels"
)

const certificatePEMType = "CERTIFICATE"

func TestClientCertificateClaim_PublishesPairWhenIssuanceSecretAppears(t *testing.T) {
	ctx, cli := startDatabaseClaimEnv(t,
		certManagerCRD("issuers", "Issuer"),
		certManagerCRD("certificates", "Certificate"),
	)
	g := NewWithT(t)

	serverCA := clientCertForRole(t, "test-ca")

	const (
		operatorNS = moduleconfig.DefaultOperatorNS
		adminNS    = "db-admin"
		claimNS    = "cert-workload"
		claimName  = "analytics"
		provider   = "shared-pg"
		issuerName = "pg-client-ca"
	)

	for _, name := range []string{operatorNS, adminNS, claimNS} {
		g.Expect(cli.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	}

	g.Expect(cli.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-admin", Namespace: adminNS},
		Data: map[string][]byte{
			postgres.SecretKeyHost:     []byte("postgres.db-admin.svc"),
			postgres.SecretKeyPort:     []byte("5432"),
			postgres.SecretKeyUser:     []byte("postgres"),
			postgres.SecretKeyPassword: []byte("admin-password"),
			postgres.SecretKeyDatabase: []byte("postgres"),
			postgres.SecretKeyCA:       serverCA,
		},
	})).To(Succeed())

	clientCA, clientCAKey := clientCA(t)
	issuer := &unstructured.Unstructured{Object: map[string]any{}}
	issuer.SetGroupVersionKind(gvk.CertManagerIssuer)
	issuer.SetName(issuerName)
	issuer.SetNamespace(operatorNS)
	g.Expect(unstructured.SetNestedField(issuer.Object, issuerName, "spec", "ca", "secretName")).To(Succeed())
	g.Expect(cli.Create(ctx, issuer)).To(Succeed())
	g.Expect(cli.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: issuerName, Namespace: operatorNS},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: clientCA,
			postgres.SecretKeyTLSKey:  encodeECPrivateKey(t, clientCAKey),
		},
	})).To(Succeed())

	dbProvider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: provider},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Name: "external-admin", Namespace: adminNS},
				Capabilities:        []infraApi.ExternalCapability{infraApi.ExternalCapabilityCreateDatabase},
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{Name: issuerName},
				},
			},
		},
	}
	g.Expect(cli.Create(ctx, dbProvider)).To(Succeed())
	dbProvider.Status.Conditions = []fwapi.Condition{{
		Type:               "Reachable",
		Status:             metav1.ConditionTrue,
		Reason:             "Synthetic",
		LastTransitionTime: metav1.Now(),
	}}
	g.Expect(cli.Status().Update(ctx, dbProvider)).To(Succeed())

	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: claimNS},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: provider},
			Database: claimName,
			Auth:     &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
	}
	g.Expect(cli.Create(ctx, claim)).To(Succeed())

	g.Eventually(func(g Gomega) {
		current := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), current)).To(Succeed())
		provisioned := conditions.FindStatusCondition(current, "Provisioned")
		g.Expect(provisioned).NotTo(BeNil())
		g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonCertificateNotReady), "%s", provisioned.Message)

		issued := &unstructured.Unstructured{}
		issued.SetGroupVersionKind(gvk.CertManagerCertificate)
		g.Expect(cli.Get(ctx, client.ObjectKey{
			Namespace: operatorNS,
			Name:      dbcontroller.ClientCertificateName(current.UID),
		}, issued)).To(Succeed())
	}).Should(Succeed(), "claim should wait on issuance and still request the Certificate")

	current := &infraApi.DatabaseClaim{}
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), current)).To(Succeed())
	role := dbcontroller.RoleNameForClientCertificate(current.UID)
	certPEM, keyPEM := leafSignedBy(t, role, clientCA, clientCAKey)
	g.Expect(cli.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.ClientCertificateName(current.UID),
			Namespace: operatorNS,
			Labels: map[string]string{
				resourcelabels.ManagedBy:      resourcelabels.ManagedByValue,
				resourcelabels.ClaimNamespace: claimNS,
			},
			Annotations: map[string]string{
				resourcelabels.ClaimName: claimName,
			},
		},
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: certPEM,
			postgres.SecretKeyTLSKey:  keyPEM,
		},
	})).To(Succeed())

	secretKey := client.ObjectKey{Namespace: claimNS, Name: claimName}
	secret := &corev1.Secret{}
	g.Eventually(func(g Gomega) {
		got := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		provisioned := conditions.FindStatusCondition(got, "Provisioned")
		g.Expect(provisioned).NotTo(BeNil())
		g.Expect(provisioned.Status).To(Equal(metav1.ConditionTrue), "%s", provisioned.Message)

		g.Expect(cli.Get(ctx, secretKey, secret)).To(Succeed())
		g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeyPassword))
		g.Expect(string(secret.Data[postgres.SecretKeyUser])).To(Equal(role))
		g.Expect(string(secret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))
		g.Expect(secret.Data[postgres.SecretKeyCA]).To(Equal(serverCA))
		g.Expect(secret.Data[postgres.SecretKeyTLSCert]).To(Equal(certPEM))
		g.Expect(secret.Data[postgres.SecretKeyTLSKey]).To(Equal(keyPEM))
		g.Expect(dbcontroller.CredentialStampMatches(secret, current.UID, role)).To(BeTrue())
	}).Should(Succeed(), "issuance Secret watch should publish the client certificate")

	secretUID := secret.UID
	originalStamp := secret.Annotations[dbcontroller.CredentialStampAnnotation]
	issuanceKey := client.ObjectKey{
		Namespace: operatorNS,
		Name:      dbcontroller.ClientCertificateName(current.UID),
	}
	issuance := &corev1.Secret{}
	g.Expect(cli.Get(ctx, issuanceKey, issuance)).To(Succeed())

	// Issuance outage with a usable published pair: keep Provisioned=True, leave
	// tls.crt/tls.key alone, and surface the blocker on the claim.
	g.Expect(cli.Delete(ctx, issuance, client.Preconditions{UID: &issuance.UID})).To(Succeed())
	g.Eventually(func(g Gomega) {
		got := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		provisioned := conditions.FindStatusCondition(got, "Provisioned")
		g.Expect(provisioned).NotTo(BeNil())
		g.Expect(provisioned.Status).To(Equal(metav1.ConditionTrue), "%s", provisioned.Message)
		g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonUserProvisioned))
		g.Expect(provisioned.Message).To(ContainSubstring("still connect while issuance is blocked"))
		g.Expect(provisioned.Message).To(ContainSubstring("client certificate is not ready"))

		g.Expect(cli.Get(ctx, secretKey, secret)).To(Succeed())
		g.Expect(secret.UID).To(Equal(secretUID))
		g.Expect(secret.Data[postgres.SecretKeyTLSCert]).To(Equal(certPEM))
		g.Expect(secret.Data[postgres.SecretKeyTLSKey]).To(Equal(keyPEM))
		g.Expect(secret.Annotations[dbcontroller.CredentialStampAnnotation]).To(Equal(originalStamp))
	}).Should(Succeed(), "missing issuance should hold the published pair and show the blocker")

	// Forced renewal: a replacement leaf from the same Issuer CA must land in
	// the existing claim Secret (same UID) with a matching stamp.
	renewedCert, renewedKey := leafSignedBy(t, role, clientCA, clientCAKey)
	g.Expect(bytes.Equal(renewedCert, certPEM)).To(BeFalse(), "renewal fixture must mint a distinct leaf")

	g.Expect(cli.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      issuanceKey.Name,
			Namespace: issuanceKey.Namespace,
			Labels: map[string]string{
				resourcelabels.ManagedBy:      resourcelabels.ManagedByValue,
				resourcelabels.ClaimNamespace: claimNS,
			},
			Annotations: map[string]string{
				resourcelabels.ClaimName: claimName,
			},
		},
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: renewedCert,
			postgres.SecretKeyTLSKey:  renewedKey,
		},
	})).To(Succeed())

	g.Eventually(func(g Gomega) {
		got := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		provisioned := conditions.FindStatusCondition(got, "Provisioned")
		g.Expect(provisioned).NotTo(BeNil())
		g.Expect(provisioned.Status).To(Equal(metav1.ConditionTrue), "%s", provisioned.Message)

		g.Expect(cli.Get(ctx, secretKey, secret)).To(Succeed())
		g.Expect(secret.UID).To(Equal(secretUID), "renewal must update the existing claim Secret")
		g.Expect(secret.Data[postgres.SecretKeyTLSCert]).To(Equal(renewedCert))
		g.Expect(secret.Data[postgres.SecretKeyTLSKey]).To(Equal(renewedKey))
		g.Expect(secret.Annotations[dbcontroller.CredentialStampAnnotation]).NotTo(Equal(originalStamp))
		g.Expect(dbcontroller.CredentialStampMatches(secret, current.UID, role)).To(BeTrue())
		g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeyPassword))
		g.Expect(string(secret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))
	}).Should(Succeed(), "issuance Secret renewal should replace tls.crt and tls.key in place")
}

func TestClientCertificateClaim_MissingIssuerIsDiagnosable(t *testing.T) {
	ctx, cli := startDatabaseClaimEnv(t,
		certManagerCRD("issuers", "Issuer"),
		certManagerCRD("certificates", "Certificate"),
	)
	g := NewWithT(t)

	serverCA := clientCertForRole(t, "test-ca")

	const (
		operatorNS = moduleconfig.DefaultOperatorNS
		adminNS    = "db-admin-missing-issuer"
		claimNS    = "cert-missing-issuer"
		claimName  = "analytics"
		provider   = "shared-pg"
		issuerName = "pg-client-ca"
	)

	for _, name := range []string{operatorNS, adminNS, claimNS} {
		g.Expect(cli.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	}

	g.Expect(cli.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-admin", Namespace: adminNS},
		Data: map[string][]byte{
			postgres.SecretKeyHost:     []byte("postgres.db-admin.svc"),
			postgres.SecretKeyPort:     []byte("5432"),
			postgres.SecretKeyUser:     []byte("postgres"),
			postgres.SecretKeyPassword: []byte("admin-password"),
			postgres.SecretKeyDatabase: []byte("postgres"),
			postgres.SecretKeyCA:       serverCA,
		},
	})).To(Succeed())

	dbProvider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: provider},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Name: "external-admin", Namespace: adminNS},
				Capabilities:        []infraApi.ExternalCapability{infraApi.ExternalCapabilityCreateDatabase},
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{Name: issuerName},
				},
			},
		},
	}
	g.Expect(cli.Create(ctx, dbProvider)).To(Succeed())
	dbProvider.Status.Conditions = []fwapi.Condition{{
		Type:               "Reachable",
		Status:             metav1.ConditionTrue,
		Reason:             "Synthetic",
		LastTransitionTime: metav1.Now(),
	}}
	g.Expect(cli.Status().Update(ctx, dbProvider)).To(Succeed())

	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: claimNS},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: provider},
			Database: claimName,
			Auth:     &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
	}
	g.Expect(cli.Create(ctx, claim)).To(Succeed())

	g.Eventually(func(g Gomega) {
		got := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		provisioned := conditions.FindStatusCondition(got, "Provisioned")
		g.Expect(provisioned).NotTo(BeNil())
		g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonIssuerNotFound), "%s", provisioned.Message)
		g.Expect(provisioned.Message).To(ContainSubstring(issuerName))
		g.Expect(provisioned.Message).To(ContainSubstring(operatorNS))
	}).Should(Succeed(), "missing Issuer must stay Provisioned=False with IssuerNotFound")
}

func TestClientCertificateClaim_MissingAdminCAIsDiagnosable(t *testing.T) {
	ctx, cli := startDatabaseClaimEnv(t,
		certManagerCRD("issuers", "Issuer"),
		certManagerCRD("certificates", "Certificate"),
	)
	g := NewWithT(t)

	const (
		operatorNS = moduleconfig.DefaultOperatorNS
		adminNS    = "db-admin-missing-ca"
		claimNS    = "cert-missing-ca"
		claimName  = "analytics"
		provider   = "shared-pg"
		issuerName = "pg-client-ca"
	)

	for _, name := range []string{operatorNS, adminNS, claimNS} {
		g.Expect(cli.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	}

	g.Expect(cli.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-admin", Namespace: adminNS},
		Data: map[string][]byte{
			postgres.SecretKeyHost:     []byte("postgres.db-admin.svc"),
			postgres.SecretKeyPort:     []byte("5432"),
			postgres.SecretKeyUser:     []byte("postgres"),
			postgres.SecretKeyPassword: []byte("admin-password"),
			postgres.SecretKeyDatabase: []byte("postgres"),
		},
	})).To(Succeed())

	issuer := &unstructured.Unstructured{Object: map[string]any{}}
	issuer.SetGroupVersionKind(gvk.CertManagerIssuer)
	issuer.SetName(issuerName)
	issuer.SetNamespace(operatorNS)
	g.Expect(cli.Create(ctx, issuer)).To(Succeed())

	dbProvider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: provider},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Name: "external-admin", Namespace: adminNS},
				Capabilities:        []infraApi.ExternalCapability{infraApi.ExternalCapabilityCreateDatabase},
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{Name: issuerName},
				},
			},
		},
	}
	g.Expect(cli.Create(ctx, dbProvider)).To(Succeed())
	dbProvider.Status.Conditions = []fwapi.Condition{{
		Type:               "Reachable",
		Status:             metav1.ConditionTrue,
		Reason:             "Synthetic",
		LastTransitionTime: metav1.Now(),
	}}
	g.Expect(cli.Status().Update(ctx, dbProvider)).To(Succeed())

	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: claimNS},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: provider},
			Database: claimName,
			Auth:     &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
	}
	g.Expect(cli.Create(ctx, claim)).To(Succeed())

	g.Eventually(func(g Gomega) {
		got := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		provisioned := conditions.FindStatusCondition(got, "Provisioned")
		g.Expect(provisioned).NotTo(BeNil())
		g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonClientCertificateTLSNotReady), "%s", provisioned.Message)
	}).Should(Succeed(), "missing admin ca.crt must stay Provisioned=False with ClientCertificateTLSNotReady")
}

func TestClientCertificateClaim_InternalWaitsForClientAuthReadiness(t *testing.T) {
	ctx, cli := startDatabaseClaimEnv(t,
		certManagerCRD("issuers", "Issuer"),
		certManagerCRD("certificates", "Certificate"),
	)
	g := NewWithT(t)

	serverCA := clientCertForRole(t, "test-ca")
	clientCAPEM, clientCAKey := clientCA(t)

	const (
		operatorNS = moduleconfig.DefaultOperatorNS
		providerNS = "database-system"
		claimNS    = "cert-workload"
		claimName  = "analytics"
		provider   = "rhai-db"
	)

	for _, name := range []string{operatorNS, providerNS, claimNS} {
		g.Expect(cli.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	}

	adminSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.InternalAdminSecretName(provider),
			Namespace: providerNS,
		},
		Data: map[string][]byte{
			postgres.SecretKeyHost:     []byte("rhai-db.database-system.svc"),
			postgres.SecretKeyPort:     []byte("5432"),
			postgres.SecretKeyUser:     []byte("postgres"),
			postgres.SecretKeyPassword: []byte("admin-password"),
			postgres.SecretKeyDatabase: []byte("postgres"),
			postgres.SecretKeyCA:       serverCA,
		},
	}
	g.Expect(cli.Create(ctx, adminSecret)).To(Succeed())

	issuer := &unstructured.Unstructured{Object: map[string]any{}}
	issuer.SetGroupVersionKind(gvk.CertManagerIssuer)
	issuer.SetName(dbcontroller.InternalClientCAIssuerName(provider))
	issuer.SetNamespace(operatorNS)
	signingSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: operatorNS, Name: issuer.GetName() + "-key"},
		Type:       corev1.SecretTypeTLS,
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: clientCAPEM,
			postgres.SecretKeyTLSKey:  encodeECPrivateKey(t, clientCAKey),
		},
	}
	g.Expect(cli.Create(ctx, signingSecret)).To(Succeed())
	g.Expect(unstructured.SetNestedField(issuer.Object, signingSecret.Name, "spec", "ca", "secretName")).To(Succeed())
	g.Expect(cli.Create(ctx, issuer)).To(Succeed())

	dbProvider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: provider},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				Namespace:  providerNS,
				Storage:    infraApi.StorageSpec{Size: resource.MustParse("1Gi")},
				TLS:        &infraApi.InternalProviderTLSSpec{},
				ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
			},
		},
	}
	g.Expect(cli.Create(ctx, dbProvider)).To(Succeed())
	publicTrust, clientAuth := pginstance.ClientAuthConfig(
		providerNS, dbcontroller.InternalClientAuthConfigMapName(provider), clientCAPEM,
	)
	ca, _ := pem.Decode(clientCAPEM)
	g.Expect(ca).NotTo(BeNil())
	caRevision := fmt.Sprintf("%x", sha256.Sum256(ca.Bytes))
	publicTrust.Annotations = map[string]string{dbcontroller.InternalClientCARevisionAnnotation: caRevision}
	g.Expect(controllerutil.SetControllerReference(dbProvider, publicTrust, cli.Scheme())).To(Succeed())
	g.Expect(cli.Create(ctx, publicTrust)).To(Succeed())
	// Envtest has no StatefulSet controller to report the completed rollout.
	serviceName := dbcontroller.InternalServiceName(provider)
	podLabels := map[string]string{"app": serviceName}
	statefulSet := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: serviceName, Namespace: providerNS},
		Spec: appsv1.StatefulSetSpec{
			ServiceName: serviceName,
			Replicas:    new(pginstance.InternalPostgresReplicaCount),
			Selector:    &metav1.LabelSelector{MatchLabels: podLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      podLabels,
					Annotations: map[string]string{pginstance.ClientAuthConfigHashAnnotation: clientAuth.ConfigHash},
				},
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "postgresql", Image: "postgres:16"}}},
			},
		},
	}
	g.Expect(cli.Create(ctx, statefulSet)).To(Succeed())
	statefulSet.Status = appsv1.StatefulSetStatus{
		ObservedGeneration: statefulSet.Generation,
		CurrentRevision:    "client-auth-ready",
		UpdateRevision:     "client-auth-ready",
		Replicas:           pginstance.InternalPostgresReplicaCount,
		CurrentReplicas:    pginstance.InternalPostgresReplicaCount,
		UpdatedReplicas:    pginstance.InternalPostgresReplicaCount,
		ReadyReplicas:      pginstance.InternalPostgresReplicaCount,
	}
	g.Expect(cli.Status().Update(ctx, statefulSet)).To(Succeed())
	dbProvider.Status.Conditions = []fwapi.Condition{{
		Type:               "Reachable",
		Status:             metav1.ConditionTrue,
		Reason:             "Synthetic",
		LastTransitionTime: metav1.Now(),
	}}
	g.Expect(cli.Status().Update(ctx, dbProvider)).To(Succeed())

	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: claimName, Namespace: claimNS},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: provider},
			Database: claimName,
			Auth:     &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
	}
	g.Expect(cli.Create(ctx, claim)).To(Succeed())

	current := &infraApi.DatabaseClaim{}
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), current)).To(Succeed())
		g.Expect(current.UID).NotTo(BeEmpty())
	}).Should(Succeed(), "claim UID is required to place the issuance Secret")

	role := dbcontroller.RoleNameForClientCertificate(current.UID)
	certPEM, keyPEM := leafSignedBy(t, role, clientCAPEM, clientCAKey)
	g.Expect(cli.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.ClientCertificateName(current.UID),
			Namespace: operatorNS,
			Labels: map[string]string{
				resourcelabels.ManagedBy:      resourcelabels.ManagedByValue,
				resourcelabels.ClaimNamespace: claimNS,
				resourcelabels.ClaimUID:       string(current.UID),
			},
			Annotations: map[string]string{
				resourcelabels.ClaimName: claimName,
			},
		},
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: certPEM,
			postgres.SecretKeyTLSKey:  keyPEM,
		},
	})).To(Succeed())

	g.Eventually(func(g Gomega) {
		got := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		provisioned := conditions.FindStatusCondition(got, "Provisioned")
		g.Expect(provisioned).NotTo(BeNil())
		g.Expect(provisioned.Reason).NotTo(Equal(dbcontroller.ReasonProviderBound))
	}).Should(Succeed(), "claim should leave the provider-bound pause")

	got := &infraApi.DatabaseClaim{}
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
	provisioned := conditions.FindStatusCondition(got, "Provisioned")
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse), "%s", provisioned.Message)
	g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonClientAuthNotReady), "%s", provisioned.Message)

	issued := &unstructured.Unstructured{}
	issued.SetGroupVersionKind(gvk.CertManagerCertificate)
	err := cli.Get(ctx, client.ObjectKey{
		Namespace: operatorNS,
		Name:      dbcontroller.ClientCertificateName(got.UID),
	}, issued)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"Internal ClientCertificate must not request a Certificate, got: %v", err)

	secret := &corev1.Secret{}
	err = cli.Get(ctx, client.ObjectKey{Namespace: claimNS, Name: claimName}, secret)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"Internal ClientCertificate must not publish credentials, got: %v", err)

	g.Consistently(func(g Gomega) {
		still := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), still)).To(Succeed())
		cond := conditions.FindStatusCondition(still, "Provisioned")
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(cond.Reason).To(Equal(dbcontroller.ReasonClientAuthNotReady), "%s", cond.Message)
	}, 2*time.Second, 100*time.Millisecond).Should(Succeed(),
		"Internal ClientCertificate must stay pending after an Issuer and pair are present")

	setClientAuthStatus := func(
		loginStatus metav1.ConditionStatus, loginReason string, issuanceStatus metav1.ConditionStatus,
	) {
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(dbProvider), dbProvider)).To(Succeed())
		conditions.SetStatusCondition(dbProvider, fwapi.Condition{
			Type:               dbcontroller.ConditionClientAuthReady,
			Status:             loginStatus,
			Reason:             loginReason,
			ObservedGeneration: dbProvider.Generation,
			LastTransitionTime: metav1.Now(),
		})
		conditions.SetStatusCondition(dbProvider, fwapi.Condition{
			Type:               dbcontroller.ConditionClientCertificateIssuanceReady,
			Status:             issuanceStatus,
			Reason:             "Synthetic",
			ObservedGeneration: dbProvider.Generation,
			LastTransitionTime: metav1.Now(),
		})
		g.Expect(cli.Status().Update(ctx, dbProvider)).To(Succeed())
	}
	setClientAuthStatus(metav1.ConditionTrue, "Synthetic", metav1.ConditionFalse)
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		cond := conditions.FindStatusCondition(got, dbcontroller.ConditionProvisioned)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal(dbcontroller.ReasonClientCertificateIssuanceNotReady))
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(apierrors.IsNotFound(cli.Get(ctx, client.ObjectKeyFromObject(claim), secret))).To(BeTrue())
	}).Should(Succeed(), "a new claim should wait for issuance even when PostgreSQL can accept certificate logins")
	setClientAuthStatus(metav1.ConditionTrue, "Synthetic", metav1.ConditionTrue)
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		cond := conditions.FindStatusCondition(got, dbcontroller.ConditionProvisioned)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "%s", cond.Message)
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), secret)).To(Succeed())
		g.Expect(string(secret.Data[postgres.SecretKeyUser])).To(Equal(role))
		g.Expect(secret.Data[postgres.SecretKeyCA]).To(Equal(serverCA))
		g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeyPassword))
	}).Should(Succeed(), "the provider status update should let the claim publish a certificate login")

	secretUID := secret.UID
	wantData := secret.DeepCopy().Data
	readyMessage := conditions.FindStatusCondition(got, dbcontroller.ConditionProvisioned).Message
	checkPublishedCredentials := func(description string) {
		g.Eventually(func(g Gomega) {
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
			cond := conditions.FindStatusCondition(got, dbcontroller.ConditionProvisioned)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "%s", cond.Message)
			g.Expect(cond.Message).To(ContainSubstring("still connect while issuance is blocked"))
			g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), secret)).To(Succeed())
			g.Expect(secret.UID).To(Equal(secretUID))
			g.Expect(maps.EqualFunc(secret.Data, wantData, bytes.Equal)).
				To(BeTrue(), "published credentials should be preserved")
		}).Should(Succeed(), description)
	}
	setClientAuthStatus(
		metav1.ConditionUnknown, dbcontroller.ReasonClientCertificatePostgresVersionUnknown, metav1.ConditionFalse,
	)
	newClaim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: claimNS, Name: "new-certificate-claim"},
		Spec:       claim.Spec,
	}
	g.Expect(cli.Create(ctx, newClaim)).To(Succeed())
	newCertificateKey := client.ObjectKey{Namespace: operatorNS, Name: dbcontroller.ClientCertificateName(newClaim.UID)}
	checkPublishedCredentials("the published credentials should be verified while the server version is unknown")
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(newClaim), newClaim)).To(Succeed())
		cond := conditions.FindStatusCondition(newClaim, dbcontroller.ConditionProvisioned)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal(dbcontroller.ReasonClientCertificateIssuanceNotReady))
		g.Expect(cond.Status).To(Equal(metav1.ConditionFalse))
		g.Expect(apierrors.IsNotFound(cli.Get(ctx, newCertificateKey, issued))).To(BeTrue())
	}).Should(Succeed(), "a new claim should wait for version verification before requesting a Certificate")
	setClientAuthStatus(metav1.ConditionTrue, "Synthetic", metav1.ConditionTrue)
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, newCertificateKey, issued)).To(Succeed())
		uris, _, err := unstructured.NestedStringSlice(issued.Object, "spec", "uris")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(uris).To(ContainElement("urn:opendatahub:client-ca:" + caRevision))
	}).Should(Succeed(), "new issuance should resume after the provider verifies the server version")
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		cond := conditions.FindStatusCondition(got, dbcontroller.ConditionProvisioned)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue), "%s", cond.Message)
		g.Expect(cond.Message).To(Equal(readyMessage))
	}).Should(Succeed(), "the existing claim should finish provisioning after the version check")

	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(dbProvider), dbProvider)).To(Succeed())
	previousProvider := dbProvider.DeepCopy()
	dbProvider.Spec.Internal.Storage.Size = resource.MustParse("2Gi")
	g.Expect(cli.Patch(ctx, dbProvider, client.MergeFrom(previousProvider))).To(Succeed())
	g.Expect(dbProvider.Generation).To(BeNumerically(">", previousProvider.Generation))
	checkPublishedCredentials("the published credentials should be verified while provider readiness is stale")

	rotatedCA := clientCertForRole(t, "rotated-server-ca")
	adminSecret.Data[postgres.SecretKeyCA] = rotatedCA
	g.Expect(cli.Update(ctx, adminSecret)).To(Succeed())
	wantData[postgres.SecretKeyCA] = rotatedCA
	g.Expect(cli.Delete(ctx, signingSecret, client.Preconditions{UID: &signingSecret.UID})).To(Succeed())
	setClientAuthStatus(metav1.ConditionTrue, "Synthetic", metav1.ConditionFalse)
	g.Eventually(func(g Gomega) {
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		cond := conditions.FindStatusCondition(got, dbcontroller.ConditionProvisioned)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Message).To(ContainSubstring("still connect while issuance is blocked"))
		g.Expect(cond.Status).To(Equal(metav1.ConditionTrue))
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), secret)).To(Succeed())
		g.Expect(secret.UID).To(Equal(secretUID))
		g.Expect(maps.EqualFunc(secret.Data, wantData, bytes.Equal)).To(BeTrue(), "only ca.crt should change")
	}).Should(Succeed(), "an issuance outage should keep the working pair provisioned and refresh only its server trust")
}

func certManagerCRD(plural, kind string) *apiextensionsv1.CustomResourceDefinition {
	preserve := true
	return &apiextensionsv1.CustomResourceDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: plural + ".cert-manager.io"},
		Spec: apiextensionsv1.CustomResourceDefinitionSpec{
			Group: "cert-manager.io",
			Names: apiextensionsv1.CustomResourceDefinitionNames{
				Plural: plural,
				Kind:   kind,
			},
			Scope: apiextensionsv1.NamespaceScoped,
			Versions: []apiextensionsv1.CustomResourceDefinitionVersion{{
				Name:    "v1",
				Served:  true,
				Storage: true,
				Schema: &apiextensionsv1.CustomResourceValidation{
					OpenAPIV3Schema: &apiextensionsv1.JSONSchemaProps{
						Type:                   "object",
						XPreserveUnknownFields: &preserve,
					},
				},
			}},
		},
	}
}

func clientCertForRole(t *testing.T, role string) []byte {
	t.Helper()
	g := NewWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: role},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	g.Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: certificatePEMType, Bytes: der})
}

func clientCA(t *testing.T) (certPEM []byte, key *ecdsa.PrivateKey) {
	t.Helper()
	g := NewWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "client-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	g.Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: certificatePEMType, Bytes: der}), key
}

func leafSignedBy(t *testing.T, role string, caCertPEM []byte, caKey *ecdsa.PrivateKey) (certPEM, keyPEM []byte) {
	t.Helper()
	g := NewWithT(t)
	block, _ := pem.Decode(caCertPEM)
	g.Expect(block).NotTo(BeNil())
	caCert, err := x509.ParseCertificate(block.Bytes)
	g.Expect(err).NotTo(HaveOccurred())
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: role},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	g.Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: certificatePEMType, Bytes: der}), encodeECPrivateKey(t, key)
}

func encodeECPrivateKey(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	g := NewWithT(t)
	keyBytes, err := x509.MarshalECPrivateKey(key)
	g.Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
}
