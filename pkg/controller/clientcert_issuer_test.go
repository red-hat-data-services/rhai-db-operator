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

package controller_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/url"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/controller/claimerrors"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
)

const testOperatorNamespace = "odh-db-operator-system"

func TestResolveClientCertificateIssuer_Internal(t *testing.T) {
	g := NewWithT(t)

	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "rhai-db"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				Namespace:  "opendatahub-db",
				TLS:        &infraApi.InternalProviderTLSSpec{},
				ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
			},
		},
	}

	got, err := controller.ResolveClientCertificateIssuer(provider, testOperatorNamespace)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got.Namespace).To(Equal(testOperatorNamespace))
	g.Expect(got.IssuerRef.Name).To(Equal("rhai-db-client-ca"))
	g.Expect(got.IssuerRef.Kind).To(Equal("Issuer"))
	g.Expect(got.IssuerRef.Group).To(Equal("cert-manager.io"))
}

func TestResolveClientCertificateIssuer_InternalUsesOperatorNamespace(t *testing.T) {
	g := NewWithT(t)

	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "rhai-db"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				TLS:        &infraApi.InternalProviderTLSSpec{},
				ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
			},
		},
	}

	got, err := controller.ResolveClientCertificateIssuer(provider, testOperatorNamespace)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got.Namespace).To(Equal(testOperatorNamespace))
	g.Expect(got.IssuerRef.Name).To(Equal("rhai-db-client-ca"))
}

func TestResolveClientCertificateIssuer_External(t *testing.T) {
	g := NewWithT(t)

	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{Name: "pg-client-ca"},
				},
			},
		},
	}

	got, err := controller.ResolveClientCertificateIssuer(provider, testOperatorNamespace)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got.Namespace).To(Equal(testOperatorNamespace),
		"External claim Certificates are created in the operator namespace")
	g.Expect(got.IssuerRef.Name).To(Equal("pg-client-ca"))
	g.Expect(got.IssuerRef.Kind).To(Equal("Issuer"))
	g.Expect(got.IssuerRef.Group).To(Equal("cert-manager.io"))

	provider.Spec.External.ClientAuth.IssuerRef.Group = "cert-manager.io"
	got, err = controller.ResolveClientCertificateIssuer(provider, testOperatorNamespace)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got.IssuerRef.Group).To(Equal("cert-manager.io"))
}

func TestResolveClientCertificateIssuer_Unsupported(t *testing.T) {
	cases := []struct {
		name     string
		provider *infraApi.DatabaseProvider
		detail   string
	}{
		{
			name:     "nil provider",
			provider: nil,
			detail:   "no DatabaseProvider is bound",
		},
		{
			name: "internal without clientAuth",
			provider: &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "rhai-db"},
				Spec: infraApi.DatabaseProviderSpec{
					Type:     infraApi.ProviderTypeInternal,
					Internal: &infraApi.InternalProviderSpec{TLS: &infraApi.InternalProviderTLSSpec{}},
				},
			},
			detail: "spec.internal.clientAuth is not set",
		},
		{
			name: "internal without TLS",
			provider: &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "rhai-db"},
				Spec: infraApi.DatabaseProviderSpec{
					Type: infraApi.ProviderTypeInternal,
					Internal: &infraApi.InternalProviderSpec{
						ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
					},
				},
			},
			detail: "server TLS is not enabled",
		},
		{
			name: "internal without spec.internal",
			provider: &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "rhai-db"},
				Spec:       infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal},
			},
			detail: "spec.internal is required",
		},
		{
			name: "external without clientAuth",
			provider: &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-pg"},
				Spec: infraApi.DatabaseProviderSpec{
					Type:     infraApi.ProviderTypeExternal,
					External: &infraApi.ExternalProviderSpec{},
				},
			},
			detail: "spec.external.clientAuth is not set",
		},
		{
			name: "external without issuer name",
			provider: &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-pg"},
				Spec: infraApi.DatabaseProviderSpec{
					Type: infraApi.ProviderTypeExternal,
					External: &infraApi.ExternalProviderSpec{
						ClientAuth: &infraApi.ExternalProviderClientAuthSpec{},
					},
				},
			},
			detail: "spec.external.clientAuth.issuerRef.name is required",
		},
		{
			name: "external without spec.external",
			provider: &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-pg"},
				Spec:       infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeExternal},
			},
			detail: "spec.external is required",
		},
		{
			name: "external ClusterIssuer",
			provider: &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-pg"},
				Spec: infraApi.DatabaseProviderSpec{
					Type: infraApi.ProviderTypeExternal,
					External: &infraApi.ExternalProviderSpec{
						ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
							IssuerRef: infraApi.CertManagerIssuerRef{
								Name: "cluster-client-ca",
								Kind: "ClusterIssuer",
							},
						},
					},
				},
			},
			detail: "spec.external.clientAuth.issuerRef.kind must be Issuer",
		},
		{
			name: "external non-cert-manager group",
			provider: &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "shared-pg"},
				Spec: infraApi.DatabaseProviderSpec{
					Type: infraApi.ProviderTypeExternal,
					External: &infraApi.ExternalProviderSpec{
						ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
							IssuerRef: infraApi.CertManagerIssuerRef{
								Name:  "pg-client-ca",
								Group: "weird.example.io",
							},
						},
					},
				},
			},
			detail: "spec.external.clientAuth.issuerRef.group must be cert-manager.io",
		},
		{
			name: "unknown provider type",
			provider: &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "odd"},
				Spec:       infraApi.DatabaseProviderSpec{Type: "SomethingElse"},
			},
			detail: `unsupported provider type "SomethingElse"`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			_, err := controller.ResolveClientCertificateIssuer(tc.provider, testOperatorNamespace)
			providerName := ""
			if tc.provider != nil {
				providerName = tc.provider.Name
			}
			g.Expect(err).To(MatchError(claimerrors.ClientCertificateNotSupported{
				Provider: providerName,
				Detail:   tc.detail,
			}))
		})
	}
}

func TestRequireClientCertificateServerTrust(t *testing.T) {
	t.Run("ready with server CA", func(t *testing.T) {
		g := NewWithT(t)
		g.Expect(controller.RequireClientCertificateServerTrust("rhai-db", postgres.Config{
			SSLRootCert: parseableCAPEM(t),
		})).To(Succeed())
	})
	t.Run("not ready without server CA", func(t *testing.T) {
		g := NewWithT(t)
		err := controller.RequireClientCertificateServerTrust("rhai-db", postgres.Config{
			SSLMode: postgres.SSLModeRequire,
		})
		g.Expect(err).To(MatchError(claimerrors.ClientCertificateTLSNotReady{Provider: "rhai-db"}))
	})
	t.Run("invalid server CA", func(t *testing.T) {
		g := NewWithT(t)
		invalidCA := "-----BEGIN CERTIFICATE-----\nca\n-----END CERTIFICATE-----"
		err := controller.RequireClientCertificateServerTrust("rhai-db", postgres.Config{
			SSLRootCert: invalidCA,
		})
		g.Expect(err).To(MatchError(claimerrors.ClientCertificateServerTrustInvalid{Provider: "rhai-db"}))
		g.Expect(err.Error()).NotTo(ContainSubstring(invalidCA))
	})
}

func TestGetClientCertificateIssuer(t *testing.T) {
	t.Run("namespaced Issuer found", func(t *testing.T) {
		g := NewWithT(t)
		cli := fake.NewClientBuilder().Build()
		issuerObj := certManagerObject(gvk.CertManagerIssuer, "rhai-db-client-ca", "opendatahub-db")
		g.Expect(cli.Create(context.Background(), issuerObj)).To(Succeed())

		got, err := controller.GetClientCertificateIssuer(context.Background(), cli, controller.ClientCertificateIssuer{
			Namespace: "opendatahub-db",
			IssuerRef: infraApi.CertManagerIssuerRef{
				Name:  "rhai-db-client-ca",
				Kind:  gvk.CertManagerIssuer.Kind,
				Group: gvk.CertManagerIssuer.Group,
			},
		})
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(got.GetName()).To(Equal("rhai-db-client-ca"))
		g.Expect(got.GetNamespace()).To(Equal("opendatahub-db"))
	})

	t.Run("namespaced Issuer not found", func(t *testing.T) {
		g := NewWithT(t)
		cli := fake.NewClientBuilder().Build()
		got, err := controller.GetClientCertificateIssuer(context.Background(), cli, controller.ClientCertificateIssuer{
			Namespace: "opendatahub-db",
			IssuerRef: infraApi.CertManagerIssuerRef{
				Name:  "missing",
				Kind:  gvk.CertManagerIssuer.Kind,
				Group: gvk.CertManagerIssuer.Group,
			},
		})
		g.Expect(got).To(BeNil())
		g.Expect(err).To(MatchError(claimerrors.IssuerNotFound{
			Name:      "missing",
			Namespace: "opendatahub-db",
			Kind:      "Issuer",
		}))
	})
}

func TestClientCertificateIssuanceBlocker(t *testing.T) {
	resolved := controller.ClientCertificateIssuer{
		Namespace: "opendatahub-db",
		IssuerRef: infraApi.CertManagerIssuerRef{
			Name:  "rhai-db-client-ca",
			Kind:  gvk.CertManagerIssuer.Kind,
			Group: gvk.CertManagerIssuer.Group,
		},
	}
	const certName = "cc-550e8400-e29b-41d4-a716-446655440000"
	const (
		issuerBlocker = "Issuer DoesNotExist; inspect Issuer opendatahub-db/rhai-db-client-ca"
		certBlocker   = "Certificate Failed; inspect Certificate opendatahub-db/" + certName
	)

	cases := []struct {
		name    string
		objects []unstructured.Unstructured
		want    string
	}{
		{
			name: "pending Certificate Issuing",
			objects: []unstructured.Unstructured{
				*withReadyCondition(
					certManagerObject(gvk.CertManagerIssuer, resolved.IssuerRef.Name, resolved.Namespace),
					"True", "Ready", ""),
				*withPendingIssuance(
					certManagerObject(gvk.CertManagerCertificate, certName, resolved.Namespace)),
			},
		},
		{
			name: "issued Certificate is not a blocker",
			objects: []unstructured.Unstructured{
				*withIssuedCertificate(
					certManagerObject(gvk.CertManagerCertificate, certName, resolved.Namespace)),
			},
		},
		{
			name: "Issuer missing CA Secret",
			objects: []unstructured.Unstructured{
				*withReadyCondition(
					certManagerObject(gvk.CertManagerIssuer, resolved.IssuerRef.Name, resolved.Namespace),
					"False", "DoesNotExist", `secret "rhai-db-client-ca" not found`),
			},
			want: issuerBlocker,
		},
		{
			name: "waiting Certificate DoesNotExist does not hide Issuer",
			objects: []unstructured.Unstructured{
				*withReadyCondition(
					certManagerObject(gvk.CertManagerIssuer, resolved.IssuerRef.Name, resolved.Namespace),
					"False", "DoesNotExist", `secret "rhai-db-client-ca" not found`),
				*withWaitingForIssuanceSecret(
					certManagerObject(gvk.CertManagerCertificate, certName, resolved.Namespace)),
			},
			want: issuerBlocker,
		},
		{
			name: "waiting Certificate DoesNotExist stays pending",
			objects: []unstructured.Unstructured{
				*withReadyCondition(
					certManagerObject(gvk.CertManagerIssuer, resolved.IssuerRef.Name, resolved.Namespace),
					"True", "Ready", ""),
				*withWaitingForIssuanceSecret(
					certManagerObject(gvk.CertManagerCertificate, certName, resolved.Namespace)),
			},
		},
		{
			name: "Certificate failed attempt",
			objects: []unstructured.Unstructured{
				*withReadyCondition(
					certManagerObject(gvk.CertManagerIssuer, resolved.IssuerRef.Name, resolved.Namespace),
					"True", "Ready", ""),
				*withFailedIssuance(
					certManagerObject(gvk.CertManagerCertificate, certName, resolved.Namespace),
					"Failed", "error getting keypair"),
			},
			want: certBlocker,
		},
		{
			name: "Certificate failedIssuanceAttempts while retrying",
			objects: []unstructured.Unstructured{
				*withRetryingFailedIssuance(
					certManagerObject(gvk.CertManagerCertificate, certName, resolved.Namespace),
					"Waiting for CertificateRequest"),
			},
			want: certBlocker,
		},
		{
			name: "Certificate failure wins over Issuer blocker",
			objects: []unstructured.Unstructured{
				*withReadyCondition(
					certManagerObject(gvk.CertManagerIssuer, resolved.IssuerRef.Name, resolved.Namespace),
					"False", "DoesNotExist", `secret "rhai-db-client-ca" not found`),
				*withFailedIssuance(
					certManagerObject(gvk.CertManagerCertificate, certName, resolved.Namespace),
					"Failed", "error getting keypair"),
			},
			want: certBlocker,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			objs := make([]client.Object, 0, len(tc.objects))
			for i := range tc.objects {
				objs = append(objs, &tc.objects[i])
			}
			cli := fake.NewClientBuilder().WithObjects(objs...).Build()
			got := controller.ClientCertificateIssuanceBlocker(
				context.Background(), cli, resolved, certName)
			g.Expect(got).To(Equal(tc.want))
			g.Expect(got).NotTo(ContainSubstring("not found"))
			g.Expect(got).NotTo(ContainSubstring("error getting keypair"))
			g.Expect(got).NotTo(ContainSubstring("Waiting for CertificateRequest"))
		})
	}
}

func TestDesiredClientCertificate(t *testing.T) {
	g := NewWithT(t)

	uid := types.UID("550e8400-e29b-41d4-a716-446655440000")
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: uid},
		Spec: infraApi.DatabaseClaimSpec{
			Auth: &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
	}
	issuer := controller.ClientCertificateIssuer{
		Namespace: "opendatahub-db",
		IssuerRef: infraApi.CertManagerIssuerRef{Name: "rhai-db-client-ca"},
	}

	cert := controller.DesiredClientCertificate(claim, issuer)
	g.Expect(cert).NotTo(BeNil())
	g.Expect(cert.GetAPIVersion()).To(Equal("cert-manager.io/v1"))
	g.Expect(cert.GetKind()).To(Equal("Certificate"))
	g.Expect(cert.GetName()).To(Equal("cc-550e8400-e29b-41d4-a716-446655440000"))
	g.Expect(cert.GetNamespace()).To(Equal("opendatahub-db"))
	g.Expect(cert.GetOwnerReferences()).To(BeEmpty())
	g.Expect(cert.GetLabels()).To(HaveKeyWithValue("app.opendatahub.io/db-operator", "true"))
	g.Expect(cert.GetLabels()).To(HaveKeyWithValue("db.infrastructure.opendatahub.io/claim-namespace", "app"))
	g.Expect(cert.GetLabels()).To(HaveKeyWithValue("db.infrastructure.opendatahub.io/claim-uid", string(uid)))
	g.Expect(cert.GetLabels()).NotTo(HaveKey("db.infrastructure.opendatahub.io/claim-name"))
	g.Expect(cert.GetAnnotations()).To(HaveKeyWithValue("db.infrastructure.opendatahub.io/claim-name", "analytics"))

	secretName, _, err := unstructured.NestedString(cert.Object, "spec", "secretName")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secretName).To(Equal(cert.GetName()))

	commonName, _, err := unstructured.NestedString(cert.Object, "spec", "commonName")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(commonName).To(Equal("c_550e8400_e29b_41d4_a716_446655440000"))

	uris, _, err := unstructured.NestedStringSlice(cert.Object, "spec", "uris")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(uris).To(Equal([]string{"urn:opendatahub:databaseclaim:" + string(uid)}))

	usages, _, err := unstructured.NestedStringSlice(cert.Object, "spec", "usages")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(usages).To(Equal([]string{"client auth"}))

	rotation, _, err := unstructured.NestedString(cert.Object, "spec", "privateKey", "rotationPolicy")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(rotation).To(Equal("Always"))

	issuerName, _, err := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(issuerName).To(Equal("rhai-db-client-ca"))
	issuerKind, _, err := unstructured.NestedString(cert.Object, "spec", "issuerRef", "kind")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(issuerKind).To(Equal("Issuer"))
	issuerGroup, _, err := unstructured.NestedString(cert.Object, "spec", "issuerRef", "group")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(issuerGroup).To(Equal("cert-manager.io"))

	secretLabels, _, err := unstructured.NestedStringMap(cert.Object, "spec", "secretTemplate", "labels")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secretLabels).To(Equal(cert.GetLabels()))
	secretAnnotations, _, err := unstructured.NestedStringMap(cert.Object, "spec", "secretTemplate", "annotations")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secretAnnotations).To(Equal(cert.GetAnnotations()))
}

func TestValidateClientCertificatePair_EmptyIsNotReady(t *testing.T) {
	g := NewWithT(t)
	g.Expect(controller.ValidateClientCertificatePair(nil, nil, "role", nil)).
		To(MatchError(claimerrors.CertificateNotReady{}))
}

func TestInternalClientCertificateRetriesLeafSignedByPreviousCA(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	const revision = "replacement"
	claim := &infraApi.DatabaseClaim{ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: "claim-uid"}}
	role := controller.RoleNameForClientCertificate(claim.UID)
	issuer := controller.ClientCertificateIssuer{
		Namespace:  testOperatorNamespace,
		IssuerRef:  infraApi.CertManagerIssuerRef{Name: "rhai-db-client-ca"},
		CARevision: revision,
	}
	previousCA, previousKey := testCA(t, "client-ca")
	activeCA, activeKey := testCA(t, "client-ca")
	cert := controller.DesiredClientCertificate(claim, issuer)
	key := client.ObjectKeyFromObject(cert)
	issuance := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name}}
	cli := fake.NewClientBuilder().WithObjects(cert, issuance).Build()
	g.Expect(cli.Get(ctx, key, issuance)).To(Succeed())

	updateLeaf := func(ca []byte, signingKey *ecdsa.PrivateKey, uri string) {
		parsed, err := url.Parse(uri)
		g.Expect(err).NotTo(HaveOccurred())
		certPEM, keyPEM := leafSignedBy(t, role, ca, signingKey, parsed)
		issuance.Data = map[string][]byte{postgres.SecretKeyTLSCert: certPEM, postgres.SecretKeyTLSKey: keyPEM}
		g.Expect(cli.Update(ctx, issuance)).To(Succeed())
	}
	attempt := func() string {
		value, err := controller.InternalClientCertificateAttempt(ctx, cli, claim.UID, issuer, activeCA)
		g.Expect(err).NotTo(HaveOccurred())
		return value
	}
	applyAttempt := func(value string) string {
		g.Expect(cli.Get(ctx, key, cert)).To(Succeed())
		issuer.CAAttempt = value
		desired := controller.DesiredClientCertificate(claim, issuer)
		uris, _, err := unstructured.NestedStringSlice(desired.Object, "spec", "uris")
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(uris).To(HaveLen(2))
		g.Expect(unstructured.SetNestedStringSlice(cert.Object, uris, "spec", "uris")).To(Succeed())
		g.Expect(cli.Update(ctx, cert)).To(Succeed())
		return uris[1]
	}

	updateLeaf(previousCA, previousKey, "urn:opendatahub:client-ca:previous")
	g.Expect(attempt()).To(BeEmpty(), "the current request is still pending")
	updateLeaf(previousCA, previousKey, "urn:opendatahub:client-ca:replacement")
	firstRetry := attempt()
	g.Expect(firstRetry).NotTo(BeEmpty())
	g.Expect(attempt()).To(Equal(firstRetry), "the same response produces the same retry")
	firstRetryURI := applyAttempt(firstRetry)
	g.Expect(firstRetryURI).NotTo(Equal("urn:opendatahub:client-ca:replacement"))
	g.Expect(attempt()).To(Equal(firstRetry), "wait for the requested attempt's response")

	updateLeaf(previousCA, previousKey, firstRetryURI)
	secondRetry := attempt()
	g.Expect(secondRetry).NotTo(BeEmpty())
	g.Expect(secondRetry).NotTo(Equal(firstRetry))
	secondRetryURI := applyAttempt(secondRetry)
	updateLeaf(activeCA, activeKey, secondRetryURI)
	g.Expect(attempt()).To(Equal(secondRetry), "keep the successful URI to avoid an extra issuance")
	g.Expect(controller.ClientCertificateHasCARevision(issuance.Data[postgres.SecretKeyTLSCert], revision)).To(BeTrue())
}

func TestValidateClientCertificatePair_RequiresCurrentIssuerCA(t *testing.T) {
	g := NewWithT(t)
	const role = "c_claim_role"

	caCert, caKey := testCA(t, "client-ca")
	leafCert, leafKey := leafSignedBy(t, role, caCert, caKey)
	g.Expect(controller.ValidateClientCertificatePair(leafCert, leafKey, role, caCert)).
		NotTo(HaveOccurred())

	otherCA, _ := testCA(t, "other-ca")
	g.Expect(controller.ValidateClientCertificatePair(leafCert, leafKey, role, otherCA)).
		To(MatchError(claimerrors.CertificateInvalid{
			Detail: "leaf certificate is not signed by the current issuer CA",
		}))
}

func TestValidateClientCertificatePair_TrustsOnlyFirstCertInBundle(t *testing.T) {
	g := NewWithT(t)
	const role = "c_claim_role"

	signingCA, signingKey := testCA(t, "signing-ca")
	otherCA, otherKey := testCA(t, "other-ca")
	bundle := append(append([]byte{}, signingCA...), otherCA...)

	okLeaf, okKey := leafSignedBy(t, role, signingCA, signingKey)
	g.Expect(controller.ValidateClientCertificatePair(okLeaf, okKey, role, bundle)).
		NotTo(HaveOccurred())

	badLeaf, badKey := leafSignedBy(t, role, otherCA, otherKey)
	g.Expect(controller.ValidateClientCertificatePair(badLeaf, badKey, role, bundle)).
		To(MatchError(claimerrors.CertificateInvalid{
			Detail: "leaf certificate is not signed by the current issuer CA",
		}))
}

func TestClientCertificateIssuerCAPEM(t *testing.T) {
	g := NewWithT(t)
	caCert, _ := testCA(t, "client-ca")
	issuer := certManagerObject(gvk.CertManagerIssuer, "rhai-db-client-ca", "opendatahub-db")
	g.Expect(unstructured.SetNestedField(issuer.Object, "rhai-db-client-ca", "spec", "ca", "secretName")).To(Succeed())
	caSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "rhai-db-client-ca", Namespace: "opendatahub-db"},
		Data:       map[string][]byte{postgres.SecretKeyTLSCert: caCert},
	}
	cli := fake.NewClientBuilder().WithObjects(caSecret).Build()

	got, err := controller.ClientCertificateIssuerCAPEM(context.Background(), cli, issuer)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(got).To(Equal(caCert))
}

func TestClientCertificateIssuerCAPEM_MissingCASecret(t *testing.T) {
	g := NewWithT(t)
	issuer := certManagerObject(gvk.CertManagerIssuer, "rhai-db-client-ca", "opendatahub-db")
	g.Expect(unstructured.SetNestedField(issuer.Object, "rhai-db-client-ca", "spec", "ca", "secretName")).To(Succeed())
	cli := fake.NewClientBuilder().Build()

	_, err := controller.ClientCertificateIssuerCAPEM(context.Background(), cli, issuer)
	g.Expect(err).To(MatchError(claimerrors.CertificateNotReady{
		Detail: "Issuer CA Secret not found; inspect Secret opendatahub-db/rhai-db-client-ca",
	}))
}

func testCA(t *testing.T, cn string) (certPEM []byte, key *ecdsa.PrivateKey) {
	t.Helper()
	g := NewWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: cn},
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

func leafSignedBy(
	t *testing.T, cn string, caCertPEM []byte, caKey *ecdsa.PrivateKey, uris ...*url.URL,
) (certPEM, keyPEM []byte) {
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
		Subject:      pkix.Name{CommonName: cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
		URIs:         uris,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &key.PublicKey, caKey)
	g.Expect(err).NotTo(HaveOccurred())
	keyDER, err := x509.MarshalECPrivateKey(key)
	g.Expect(err).NotTo(HaveOccurred())
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
}

func TestDesiredClientCertificate_IncompleteInput(t *testing.T) {
	g := NewWithT(t)

	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: "550e8400-e29b-41d4-a716-446655440000"},
	}
	issuer := controller.ClientCertificateIssuer{
		Namespace: "opendatahub-db",
		IssuerRef: infraApi.CertManagerIssuerRef{Name: "rhai-db-client-ca"},
	}

	g.Expect(controller.DesiredClientCertificate(nil, issuer)).To(BeNil())
	noUID := &infraApi.DatabaseClaim{ObjectMeta: metav1.ObjectMeta{Name: "analytics"}}
	g.Expect(controller.DesiredClientCertificate(noUID, issuer)).To(BeNil())
	g.Expect(controller.DesiredClientCertificate(claim, controller.ClientCertificateIssuer{
		IssuerRef: infraApi.CertManagerIssuerRef{Name: "rhai-db-client-ca"},
	})).To(BeNil())
	g.Expect(controller.DesiredClientCertificate(claim, controller.ClientCertificateIssuer{
		Namespace: "opendatahub-db",
	})).To(BeNil())
}

func parseableCAPEM(t *testing.T) string {
	t.Helper()
	g := NewWithT(t)
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	g.Expect(err).NotTo(HaveOccurred())
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func certManagerObject(kind schema.GroupVersionKind, name, namespace string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetGroupVersionKind(kind)
	obj.SetName(name)
	if namespace != "" {
		obj.SetNamespace(namespace)
	}
	return obj
}

func withReadyCondition(obj *unstructured.Unstructured, status, reason, message string) *unstructured.Unstructured {
	return withConditions(obj, []any{
		map[string]any{
			"type":    "Ready",
			"status":  status,
			"reason":  reason,
			"message": message,
		},
	})
}

func withWaitingForIssuanceSecret(obj *unstructured.Unstructured) *unstructured.Unstructured {
	return withReadyCondition(obj, "False", "DoesNotExist", "Issuing certificate")
}

func withPendingIssuance(obj *unstructured.Unstructured) *unstructured.Unstructured {
	return withConditions(obj, []any{
		map[string]any{
			"type":    "Ready",
			"status":  "False",
			"reason":  "Issuing",
			"message": "Waiting for CertificateRequest",
		},
		map[string]any{
			"type":    "Issuing",
			"status":  "True",
			"reason":  "Issuing",
			"message": "Waiting for CertificateRequest",
		},
	})
}

func withIssuedCertificate(obj *unstructured.Unstructured) *unstructured.Unstructured {
	return withConditions(obj, []any{
		map[string]any{
			"type":    "Ready",
			"status":  "True",
			"reason":  "Ready",
			"message": "",
		},
		map[string]any{
			"type":    "Issuing",
			"status":  "False",
			"reason":  "Issued",
			"message": "The certificate has been successfully issued",
		},
	})
}

func withFailedIssuance(obj *unstructured.Unstructured, reason, message string) *unstructured.Unstructured {
	obj = withConditions(obj, []any{
		map[string]any{
			"type":    "Ready",
			"status":  "False",
			"reason":  "Issuing",
			"message": "",
		},
		map[string]any{
			"type":    "Issuing",
			"status":  "False",
			"reason":  reason,
			"message": message,
		},
	})
	_ = unstructured.SetNestedField(obj.Object, int64(1), "status", "failedIssuanceAttempts")
	return obj
}

func withRetryingFailedIssuance(obj *unstructured.Unstructured, message string) *unstructured.Unstructured {
	obj = withConditions(obj, []any{
		map[string]any{
			"type":    "Ready",
			"status":  "False",
			"reason":  "Issuing",
			"message": message,
		},
		map[string]any{
			"type":    "Issuing",
			"status":  "True",
			"reason":  "Issuing",
			"message": message,
		},
	})
	_ = unstructured.SetNestedField(obj.Object, int64(1), "status", "failedIssuanceAttempts")
	return obj
}

func withConditions(obj *unstructured.Unstructured, conds []any) *unstructured.Unstructured {
	_ = unstructured.SetNestedSlice(obj.Object, conds, "status", "conditions")
	return obj
}
