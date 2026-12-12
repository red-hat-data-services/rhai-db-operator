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
	"testing"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/controller/claimerrors"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	secretvalue "github.com/opendatahub-io/opendatahub-db-operator/pkg/secret"
)

func TestApplyClaimCredentials_ADRContract(t *testing.T) {
	g := NewWithT(t)

	secret := &corev1.Secret{}
	controller.ApplyClaimCredentials(secret, postgres.Config{
		Host:        "db.example.svc",
		Port:        5432,
		SSLMode:     "",
		SSLRootCert: "-----BEGIN CERTIFICATE-----\nca\n-----END CERTIFICATE-----",
	}, "claim_role", secretvalue.FromString("Abc123xyz"), "analytics", "claim-uid")

	g.Expect(secret.Annotations[controller.CredentialStampAnnotation]).NotTo(BeEmpty(),
		"the credential stamp must be recorded for later tamper verification")
	g.Expect(secret.Annotations[postgres.AnnotationConnectionTypeProtocol]).
		To(Equal(postgres.ConnectionTypeProtocolPostgres))
	g.Expect(secret.Type).To(Equal(corev1.SecretTypeOpaque))
	g.Expect(string(secret.Data[postgres.SecretKeyHost])).To(Equal("db.example.svc"))
	g.Expect(string(secret.Data[postgres.SecretKeyPort])).To(Equal("5432"))
	g.Expect(string(secret.Data[postgres.SecretKeyUser])).To(Equal("claim_role"))
	g.Expect(string(secret.Data[postgres.SecretKeyPassword])).To(Equal("Abc123xyz"))
	g.Expect(string(secret.Data[postgres.SecretKeyDatabase])).To(Equal("analytics"))
	g.Expect(string(secret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeDisable))
	g.Expect(string(secret.Data[postgres.SecretKeyCA])).To(ContainSubstring("BEGIN CERTIFICATE"))
	g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeySchema))
	g.Expect(secret.Data).NotTo(HaveKey("uri"))
}

func TestApplyClientCertificateCredentials_Contract(t *testing.T) {
	g := NewWithT(t)

	serverCA := []byte(parseableCAPEM(t))
	clientCert := []byte("-----BEGIN CERTIFICATE-----\nclient\n-----END CERTIFICATE-----")
	clientKey := []byte("-----BEGIN PRIVATE KEY-----\nclient-key\n-----END PRIVATE KEY-----")
	issuanceCA := []byte("-----BEGIN CERTIFICATE-----\nclient-ca\n-----END CERTIFICATE-----")

	secret := &corev1.Secret{}
	g.Expect(controller.ApplyClientCertificateCredentials(secret, postgres.Config{
		Host:        "db.example.svc",
		Port:        5432,
		SSLMode:     postgres.SSLModeRequire,
		SSLRootCert: string(serverCA),
	}, "claim_role", clientCert, clientKey, "analytics", "claim-uid")).To(Succeed())

	g.Expect(secret.Annotations[controller.CredentialStampAnnotation]).NotTo(BeEmpty(),
		"the credential stamp must be recorded for later tamper verification")
	g.Expect(secret.Annotations[postgres.AnnotationConnectionTypeProtocol]).
		To(Equal(postgres.ConnectionTypeProtocolPostgres))
	g.Expect(secret.Type).To(Equal(corev1.SecretTypeOpaque))
	g.Expect(string(secret.Data[postgres.SecretKeyHost])).To(Equal("db.example.svc"))
	g.Expect(string(secret.Data[postgres.SecretKeyPort])).To(Equal("5432"))
	g.Expect(string(secret.Data[postgres.SecretKeyUser])).To(Equal("claim_role"))
	g.Expect(string(secret.Data[postgres.SecretKeyDatabase])).To(Equal("analytics"))
	g.Expect(string(secret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))
	g.Expect(secret.Data[postgres.SecretKeyCA]).To(Equal(serverCA))
	g.Expect(secret.Data[postgres.SecretKeyCA]).NotTo(Equal(issuanceCA),
		"ca.crt must be the server trust bundle, not the client issuance CA")
	g.Expect(secret.Data[postgres.SecretKeyTLSCert]).To(Equal(clientCert))
	g.Expect(secret.Data[postgres.SecretKeyTLSKey]).To(Equal(clientKey))
	g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeyPassword))
	g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeySchema))
	g.Expect(secret.Data).NotTo(HaveKey("uri"))
}

func TestApplyClientCertificateCredentials_RejectsUnparseableServerCA(t *testing.T) {
	g := NewWithT(t)

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"keep": "me"}},
		Data:       map[string][]byte{"keep": []byte("me")},
	}
	original := secret.DeepCopy()
	invalidCA := "-----BEGIN CERTIFICATE-----\nca\n-----END CERTIFICATE-----"

	err := controller.ApplyClientCertificateCredentials(secret, postgres.Config{
		Host:        "db.example.svc",
		Port:        5432,
		SSLRootCert: invalidCA,
	}, "claim_role", []byte("cert"), []byte("key"), "analytics", "claim-uid")

	g.Expect(err).To(MatchError(claimerrors.ClientCertificateServerTrustInvalid{}))
	g.Expect(err.Error()).NotTo(ContainSubstring(invalidCA))
	g.Expect(secret).To(Equal(original))
}

func TestApplyClientCertificateCredentials_StampMatchesPair(t *testing.T) {
	g := NewWithT(t)

	clientCert := []byte("client-cert")
	clientKey := []byte("client-key")
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "1"}}
	g.Expect(controller.ApplyClientCertificateCredentials(secret, postgres.Config{
		Host: "db.example.svc",
		Port: 5432,
	}, "claim_role", clientCert, clientKey, "analytics", "claim-uid")).To(Succeed())

	g.Expect(controller.CredentialStampMatches(secret, "claim-uid", "claim_role")).To(BeTrue())

	secret.Data[postgres.SecretKeyTLSCert] = []byte("other-cert")
	g.Expect(controller.CredentialStampMatches(secret, "claim-uid", "claim_role")).To(BeFalse(),
		"tampering with tls.crt must fail the stamp")
}

func TestCredentialStampMatches_PasswordAndCertStampsDoNotCollide(t *testing.T) {
	g := NewWithT(t)

	passwordSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "1"}}
	controller.ApplyClaimCredentials(passwordSecret, postgres.Config{
		Host: "db.example.svc",
		Port: 5432,
	}, "claim_role", secretvalue.FromString("Abc123xyz"), "analytics", "claim-uid")

	certSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{ResourceVersion: "1"}}
	g.Expect(controller.ApplyClientCertificateCredentials(certSecret, postgres.Config{
		Host: "db.example.svc",
		Port: 5432,
	}, "claim_role", []byte("client-cert"), []byte("client-key"), "analytics", "claim-uid")).To(Succeed())

	g.Expect(passwordSecret.Annotations[controller.CredentialStampAnnotation]).
		NotTo(Equal(certSecret.Annotations[controller.CredentialStampAnnotation]))
	g.Expect(controller.CredentialStampMatches(passwordSecret, "claim-uid", "claim_role")).To(BeTrue())
	g.Expect(controller.CredentialStampMatches(certSecret, "claim-uid", "claim_role")).To(BeTrue())
}

func TestApplySchemaClaimCredentials_AddsSchemaKey(t *testing.T) {
	g := NewWithT(t)

	secret := &corev1.Secret{}
	controller.ApplySchemaClaimCredentials(secret, postgres.Config{
		Host: "db.example.svc",
		Port: 5432,
	}, "claim_role", secretvalue.FromString("Abc123xyz"), "analytics", "app_claim", "claim-uid")

	g.Expect(string(secret.Data[postgres.SecretKeySchema])).To(Equal("app_claim"))
	g.Expect(string(secret.Data[postgres.SecretKeyDatabase])).To(Equal("analytics"))
	g.Expect(secret.Annotations[postgres.AnnotationConnectionTypeProtocol]).
		To(Equal(postgres.ConnectionTypeProtocolPostgres))
}
