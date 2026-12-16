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
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	fwapi "github.com/opendatahub-io/odh-platform-utilities/framework/api"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	moduleconfig "github.com/opendatahub-io/opendatahub-db-operator/pkg/config"
	dbcontroller "github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
	resourcelabels "github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/labels"
)

func TestClientCertificateClaim_PublishesPairWhenIssuanceSecretAppears(t *testing.T) {
	ctx, cli := startDatabaseClaimEnv(t,
		certManagerCRD("issuers", "Issuer"),
		certManagerCRD("certificates", "Certificate"),
	)
	g := NewWithT(t)

	serverCA, _ := clientCertForRole(t, "test-ca")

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
	g.Eventually(func(g Gomega) {
		got := &infraApi.DatabaseClaim{}
		g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(claim), got)).To(Succeed())
		provisioned := conditions.FindStatusCondition(got, "Provisioned")
		g.Expect(provisioned).NotTo(BeNil())
		g.Expect(provisioned.Status).To(Equal(metav1.ConditionTrue), "%s", provisioned.Message)

		secret := &corev1.Secret{}
		g.Expect(cli.Get(ctx, secretKey, secret)).To(Succeed())
		g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeyPassword))
		g.Expect(string(secret.Data[postgres.SecretKeyUser])).To(Equal(role))
		g.Expect(string(secret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))
		g.Expect(secret.Data[postgres.SecretKeyCA]).To(Equal(serverCA))
		g.Expect(secret.Data[postgres.SecretKeyTLSCert]).To(Equal(certPEM))
		g.Expect(secret.Data[postgres.SecretKeyTLSKey]).To(Equal(keyPEM))
	}).Should(Succeed(), "issuance Secret watch should publish the client certificate")
}

func TestClientCertificateClaim_MissingIssuerIsDiagnosable(t *testing.T) {
	ctx, cli := startDatabaseClaimEnv(t,
		certManagerCRD("issuers", "Issuer"),
		certManagerCRD("certificates", "Certificate"),
	)
	g := NewWithT(t)

	serverCA, _ := clientCertForRole(t, "test-ca")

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

func TestClientCertificateClaim_InternalStaysPendingWhenPairPresent(t *testing.T) {
	ctx, cli := startDatabaseClaimEnv(t,
		certManagerCRD("issuers", "Issuer"),
		certManagerCRD("certificates", "Certificate"),
	)
	g := NewWithT(t)

	serverCA, _ := clientCertForRole(t, "test-ca")

	const (
		providerNS = "database-system"
		claimNS    = "cert-workload"
		claimName  = "analytics"
		provider   = "rhai-db"
	)

	for _, name := range []string{providerNS, claimNS} {
		g.Expect(cli.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	}

	g.Expect(cli.Create(ctx, &corev1.Secret{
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
	})).To(Succeed())

	issuer := &unstructured.Unstructured{Object: map[string]any{}}
	issuer.SetGroupVersionKind(gvk.CertManagerIssuer)
	issuer.SetName(dbcontroller.InternalClientCAIssuerName(provider))
	issuer.SetNamespace(providerNS)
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
	certPEM, keyPEM := clientCertForRole(t, role)
	g.Expect(cli.Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.ClientCertificateName(current.UID),
			Namespace: providerNS,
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
	g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonClientCertificateNotSupported), "%s", provisioned.Message)

	issued := &unstructured.Unstructured{}
	issued.SetGroupVersionKind(gvk.CertManagerCertificate)
	err := cli.Get(ctx, client.ObjectKey{
		Namespace: providerNS,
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
		g.Expect(cond.Reason).To(Equal(dbcontroller.ReasonClientCertificateNotSupported), "%s", cond.Message)
	}, 2*time.Second, 100*time.Millisecond).Should(Succeed(),
		"Internal ClientCertificate must stay pending after an Issuer and pair are present")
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

func clientCertForRole(t *testing.T, role string) (certPEM, keyPEM []byte) {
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
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	return certPEM, encodeECPrivateKey(t, key)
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
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), key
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
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), encodeECPrivateKey(t, key)
}

func encodeECPrivateKey(t *testing.T, key *ecdsa.PrivateKey) []byte {
	t.Helper()
	g := NewWithT(t)
	keyBytes, err := x509.MarshalECPrivateKey(key)
	g.Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyBytes})
}
