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

package databaseclaim_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	"github.com/opendatahub-io/opendatahub-db-operator/internal/controller/databaseclaim"
	moduleconfig "github.com/opendatahub-io/opendatahub-db-operator/pkg/config"
	dbcontroller "github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/controller/claimerrors"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
	secretvalue "github.com/opendatahub-io/opendatahub-db-operator/pkg/secret"
)

func TestEnsure_CreatesNamedDatabaseWhenAllowed(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	provider := internalProvider()
	pg := &trackingClient{cfg: providerConfig()}
	cli := fakeClient(t)

	secret, err := databaseclaim.DatabaseProvisioner{
		Client:         cli,
		Claim:          claim,
		Provider:       provider,
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(secret).NotTo(BeNil())
	g.Expect(pg.createdDatabases).To(ContainElement("analytics"))
	g.Expect(pg.createdRoles).NotTo(BeEmpty())
	g.Expect(string(secret.Data[postgres.SecretKeyDatabase])).To(Equal("analytics"))
	g.Expect(secret.Annotations[postgres.AnnotationConnectionTypeProtocol]).
		To(Equal(postgres.ConnectionTypeProtocolPostgres))
	g.Expect(string(secret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeDisable))
	g.Expect(string(secret.Data[postgres.SecretKeyPassword])).To(MatchRegexp(`^[A-Za-z0-9]+$`))
}

func TestEnsure_DeniesCreateOnExternalWithoutCapability(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "external"},
		Spec: infraApi.DatabaseProviderSpec{
			Type:     infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{},
		},
	}
	pg := &trackingClient{cfg: providerConfig()}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       provider,
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.DatabaseCreateNotAllowed{Database: "analytics"}))
	g.Expect(pg.createdDatabases).To(BeEmpty())
}

func TestEnsure_DefaultDatabaseMissingIsNotCreated(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("")
	pg := &trackingClient{cfg: providerConfig()}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.DatabaseNotFound{Database: "postgres"}))
	g.Expect(pg.createdDatabases).To(BeEmpty())
}

func TestEnsure_DistinctClaimsGetDistinctRoles(t *testing.T) {
	g := NewWithT(t)
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
	}
	cli := fakeClient(t)

	a := sampleClaim("analytics")
	a.Name = "my-db"
	b := sampleClaim("analytics")
	b.Name = "my.db"

	secretA, err := databaseclaim.DatabaseProvisioner{
		Client: cli, Claim: a, Provider: internalProvider(), Postgres: pg, ProviderConfig: providerConfig(),
		ClientFactory: testDBClientFactory(pg),
	}.Ensure(context.Background())
	g.Expect(err).NotTo(HaveOccurred())

	secretB, err := databaseclaim.DatabaseProvisioner{
		Client: cli, Claim: b, Provider: internalProvider(), Postgres: pg, ProviderConfig: providerConfig(),
		ClientFactory: testDBClientFactory(pg),
	}.Ensure(context.Background())
	g.Expect(err).NotTo(HaveOccurred())

	g.Expect(string(secretA.Data[postgres.SecretKeyUser])).
		NotTo(Equal(string(secretB.Data[postgres.SecretKeyUser])))
	g.Expect(pg.createdRoles).To(HaveLen(2))
}

func TestEnsure_RotatesPasswordWhenSecretMissingButRoleExists(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	role := dbcontroller.RoleNameFor(claim.Namespace, claim.Name)
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
		roles:     map[string]bool{role: true},
	}

	secret, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.createdRoles).To(BeEmpty())
	g.Expect(pg.passwordSets).To(Equal(1))
	g.Expect(string(secret.Data[postgres.SecretKeyPassword])).To(MatchRegexp(`^[A-Za-z0-9]+$`))
	g.Expect(string(secret.Data[postgres.SecretKeyUser])).To(Equal(role))
}

func TestEnsure_RotatesPasswordWhenSecretPasswordEmpty(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.UID = "claim-a-uid"
	role := dbcontroller.RoleNameFor(claim.Namespace, claim.Name)
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
		roles:     map[string]bool{role: true},
	}
	existing := credentialsSecretOwnedBy(t, claim.Name, claim.Namespace, claim)
	existing.Data = map[string][]byte{
		postgres.SecretKeyHost:     []byte("stale.example"),
		postgres.SecretKeyPassword: []byte(""),
	}

	secret, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t, existing),
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.createdRoles).To(BeEmpty())
	g.Expect(pg.passwordSets).To(Equal(1))
	g.Expect(string(secret.Data[postgres.SecretKeyPassword])).To(MatchRegexp(`^[A-Za-z0-9]+$`))
	g.Expect(string(secret.Data[postgres.SecretKeyHost])).To(Equal(providerConfig().Host))
}

func TestEnsure_RejectsUnownedCredentialsSecret(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.UID = types.UID("claim-uid")
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
	}
	unowned := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: claim.Name, Namespace: claim.Namespace},
		Data:       map[string][]byte{postgres.SecretKeyPassword: []byte("foreign-password")},
	}
	cli := fakeClient(t, unowned)

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         cli,
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.SecretNotOwned{Secret: claim.Name}))
	g.Expect(pg.createdRoles).To(BeEmpty(), "no role work before the foreign Secret is rejected")
	g.Expect(pg.passwordSets).To(Equal(0), "the foreign Secret's password must never be reused")
}

// stampedCredentialsSecret returns the claim's credentials Secret with a
// valid credential stamp for password, built through the same writer the
// provisioner uses.
const testClaimUID = "claim-uid"

func stampedCredentialsSecret(t *testing.T, claim *infraApi.DatabaseClaim, password string) *corev1.Secret {
	t.Helper()
	role := dbcontroller.RoleNameFor(claim.Namespace, claim.Name)
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: claim.Name, Namespace: claim.Namespace}}
	dbcontroller.ApplyClaimCredentials(secret, providerConfig(), role, secretvalue.FromString(password), "analytics", claim.UID)
	return secret
}

func TestEnsure_PreservesStampedPassword(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.UID = testClaimUID
	role := dbcontroller.RoleNameFor(claim.Namespace, claim.Name)
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
		roles:     map[string]bool{role: true},
	}
	existing := credentialsSecretOwnedBy(t, claim.Name, claim.Namespace, claim)
	dbcontroller.ApplyClaimCredentials(existing, providerConfig(), role, secretvalue.FromString("original-pw"), "analytics", claim.UID)
	cli := fakeClient(t, existing)

	secret, err := databaseclaim.DatabaseProvisioner{
		Client:         cli,
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.passwordSets).To(Equal(0), "a stamp-verified password must not be rotated")
	g.Expect(string(secret.Data[postgres.SecretKeyPassword])).To(Equal("original-pw"))
}

func TestEnsure_RotatesTamperedPassword(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.UID = testClaimUID
	role := dbcontroller.RoleNameFor(claim.Namespace, claim.Name)
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
		roles:     map[string]bool{role: true},
	}
	existing := credentialsSecretOwnedBy(t, claim.Name, claim.Namespace, claim)
	dbcontroller.ApplyClaimCredentials(existing, providerConfig(), role, secretvalue.FromString("original-pw"), "analytics", claim.UID)
	existing.Data[postgres.SecretKeyPassword] = []byte("tampered-pw")
	cli := fakeClient(t, existing)

	secret, err := databaseclaim.DatabaseProvisioner{
		Client:         cli,
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.passwordSets).To(Equal(1), "a password that fails stamp verification must be rotated")
	g.Expect(string(secret.Data[postgres.SecretKeyPassword])).NotTo(Equal("tampered-pw"))
}

func TestEnsure_MigratesUnstampedOwnedSecret(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.UID = testClaimUID
	role := dbcontroller.RoleNameFor(claim.Namespace, claim.Name)
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
		roles:     map[string]bool{role: true},
	}
	existing := credentialsSecretOwnedBy(t, claim.Name, claim.Namespace, claim)
	existing.Data = map[string][]byte{postgres.SecretKeyPassword: []byte("legacy-pw")}
	cli := fakeClient(t, existing)

	secret, err := databaseclaim.DatabaseProvisioner{
		Client:         cli,
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.passwordSets).To(Equal(0), "an owned Secret from before the stamp must keep its password")
	g.Expect(string(secret.Data[postgres.SecretKeyPassword])).To(Equal("legacy-pw"))
	g.Expect(secret.Annotations[dbcontroller.CredentialStampAnnotation]).NotTo(BeEmpty(),
		"the migration path must stamp the preserved password")
}

func TestEnsure_ReAdoptsStampedSecretWithStrippedOwnerRef(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.UID = testClaimUID
	role := dbcontroller.RoleNameFor(claim.Namespace, claim.Name)
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
		roles:     map[string]bool{role: true},
	}
	existing := stampedCredentialsSecret(t, claim, "original-pw")
	cli := fakeClient(t, existing)

	secret, err := databaseclaim.DatabaseProvisioner{
		Client:         cli,
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred(), "a stamp-verified Secret must not be treated as foreign")
	g.Expect(pg.passwordSets).To(Equal(0))
	g.Expect(string(secret.Data[postgres.SecretKeyPassword])).To(Equal("original-pw"))
}

func TestEnsure_CreatesNamedDatabaseOnExternalWhenAllowed(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "external"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				Capabilities: []infraApi.ExternalCapability{
					infraApi.ExternalCapabilityCreateDatabase,
				},
			},
		},
	}
	pg := &trackingClient{cfg: providerConfig()}

	secret, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       provider,
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.createdDatabases).To(ContainElement("analytics"))
	g.Expect(claim.Status.DatabaseCreated).To(BeTrue())
	g.Expect(secret).NotTo(BeNil())
	g.Expect(string(secret.Data[postgres.SecretKeyDatabase])).To(Equal("analytics"))
}

func TestEnsure_DoesNotMarkDatabaseCreatedWhenPreexisting(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.createdDatabases).To(BeEmpty())
	g.Expect(claim.Status.DatabaseCreated).To(BeFalse())
}

func TestEnsure_ReadOnlyGrantsConnectWithoutCreate(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.Spec.Access = infraApi.AccessModeReadOnly
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.grantedConnect).To(Equal(1))
	g.Expect(pg.grantedCreate).To(Equal(0))
}

func TestEnsure_RejectsCredentialsSecretOwnedByOther(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.Name = "sc-foo"
	claim.UID = "databaseclaim-uid"
	foreignOwner := &infraApi.SchemaClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "foo",
			Namespace: claim.Namespace,
			UID:       "schemaclaim-uid",
		},
	}
	secretName := dbcontroller.SecretNameForDatabaseClaim(claim)
	g.Expect(secretName).To(Equal("sc-foo"))
	g.Expect(dbcontroller.SecretNameForSchemaClaim(foreignOwner)).To(Equal(secretName))
	foreignSecret := credentialsSecretOwnedBy(t, secretName, claim.Namespace, foreignOwner)
	originalUser := []byte("schema-role")
	foreignSecret.Data = map[string][]byte{postgres.SecretKeyUser: originalUser}
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
	}
	cli := fakeClient(t, foreignSecret)

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         cli,
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.SecretNotOwned{Secret: secretName}))
	g.Expect(pg.createdRoles).To(BeEmpty())
	stored := &corev1.Secret{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(foreignSecret), stored)).To(Succeed())
	g.Expect(stored.Data[postgres.SecretKeyUser]).To(Equal(originalUser))
}

func TestEnsure_EmptyExtensionsSkipsTargetDatabaseClient(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
	}
	factoryCalls := 0
	factory := func(ctx context.Context, cfg postgres.Config) (postgres.Client, error) {
		factoryCalls++
		return testDBClientFactory(pg)(ctx, cfg)
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  factory,
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(factoryCalls).To(Equal(0))
	g.Expect(pg.createdRoles).NotTo(BeEmpty())
}

func TestEnsure_InternalInstallsExtensionsBeforeRole(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.Spec.Extensions = []string{"vector"}
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       internalProvider(),
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.execSQLsContainingCreateExtension("vector")).To(BeTrue())
	g.Expect(pg.createdRoles).NotTo(BeEmpty())
}

func TestEnsure_ExternalMissingExtensionReturnsNotAvailable(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.Spec.Extensions = []string{"vector"}
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "external"},
		Spec: infraApi.DatabaseProviderSpec{
			Type:     infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{},
		},
	}
	pg := &trackingClient{
		cfg:                      providerConfig(),
		databases:                map[string]bool{"analytics": true},
		extensionAvailableByName: map[string]bool{"vector": false},
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       provider,
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	var missing claimerrors.ExtensionNotAvailable
	g.Expect(errors.As(err, &missing)).To(BeTrue())
	g.Expect(missing.Extensions).To(Equal([]string{"vector"}))
	g.Expect(pg.execSQLsContainingCreateExtension("vector")).To(BeFalse())
}

func TestEnsure_ExternalAvailableExtensionNeverCreates(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.Spec.Extensions = []string{"vector"}
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "external"},
		Spec: infraApi.DatabaseProviderSpec{
			Type:     infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{},
		},
	}
	pg := &trackingClient{
		cfg:                      providerConfig(),
		databases:                map[string]bool{"analytics": true},
		extensionAvailableByName: map[string]bool{"vector": true},
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:         fakeClient(t),
		Claim:          claim,
		Provider:       provider,
		Postgres:       pg,
		ProviderConfig: providerConfig(),
		ClientFactory:  testDBClientFactory(pg),
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.execSQLsContainingCreateExtension("vector")).To(BeFalse())
	g.Expect(pg.createdRoles).NotTo(BeEmpty())
}

func TestEnsure_ClientCertificatePublishesPair(t *testing.T) {
	g := NewWithT(t)
	claim := clientCertClaim()
	role := dbcontroller.RoleNameForClientCertificate(claim.UID)
	caCert, caKey := clientCA(t)
	certPEM, keyPEM := tlsPairSignedBy(t, role, caCert, caKey)
	issuer, caSecret := clientCAIssuerWithSecret(t, caCert)
	issuance := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.ClientCertificateName(claim.UID),
			Namespace: moduleconfig.DefaultOperatorNS,
		},
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: certPEM,
			postgres.SecretKeyTLSKey:  keyPEM,
		},
	}
	pg := &trackingClient{
		cfg:       tlsReadyConfig(t),
		databases: map[string]bool{"analytics": true},
	}

	secret, err := databaseclaim.DatabaseProvisioner{
		Client:            fakeClient(t, issuer, caSecret, issuance),
		Claim:             claim,
		Provider:          externalClientAuthProvider(),
		Postgres:          pg,
		ProviderConfig:    tlsReadyConfig(t),
		ClientFactory:     testDBClientFactory(pg),
		OperatorNamespace: moduleconfig.DefaultOperatorNS,
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.createdRoles).To(Equal([]string{role, postgres.ClientCertificateGroup}))
	g.Expect(pg.execSQLs).To(ContainElement(clientCertificateGroupGrantSQL(role)))
	g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeyPassword))
	g.Expect(secret.Data[postgres.SecretKeyTLSCert]).To(Equal(certPEM))
	g.Expect(secret.Data[postgres.SecretKeyTLSKey]).To(Equal(keyPEM))
	g.Expect(string(secret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))
	g.Expect(string(secret.Data[postgres.SecretKeyUser])).To(Equal(role))
}

func TestEnsure_ClientCertificateWaitsForIssuanceSecret(t *testing.T) {
	g := NewWithT(t)
	claim := clientCertClaim()
	role := dbcontroller.RoleNameForClientCertificate(claim.UID)
	caCert, _ := clientCA(t)
	issuer, caSecret := clientCAIssuerWithSecret(t, caCert)
	pg := &trackingClient{
		cfg:       tlsReadyConfig(t),
		databases: map[string]bool{"analytics": true},
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:            fakeClient(t, issuer, caSecret),
		Claim:             claim,
		Provider:          externalClientAuthProvider(),
		Postgres:          pg,
		ProviderConfig:    tlsReadyConfig(t),
		ClientFactory:     testDBClientFactory(pg),
		OperatorNamespace: moduleconfig.DefaultOperatorNS,
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.CertificateNotReady{}))
	g.Expect(pg.createdRoles).To(Equal([]string{role, postgres.ClientCertificateGroup}))
	g.Expect(pg.execSQLs).To(ContainElement(clientCertificateGroupGrantSQL(role)))
}

func TestEnsure_ClientCertificateReportsIssuerBlocker(t *testing.T) {
	g := NewWithT(t)
	claim := clientCertClaim()
	role := dbcontroller.RoleNameForClientCertificate(claim.UID)
	caCert, _ := clientCA(t)
	issuer, caSecret := clientCAIssuerWithSecret(t, caCert)
	g.Expect(unstructured.SetNestedSlice(issuer.Object, []any{
		map[string]any{
			"type":    "Ready",
			"status":  "False",
			"reason":  "DoesNotExist",
			"message": `secret "rhai-db-client-ca" not found`,
		},
	}, "status", "conditions")).To(Succeed())
	pg := &trackingClient{
		cfg:       tlsReadyConfig(t),
		databases: map[string]bool{"analytics": true},
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:            fakeClient(t, issuer, caSecret),
		Claim:             claim,
		Provider:          externalClientAuthProvider(),
		Postgres:          pg,
		ProviderConfig:    tlsReadyConfig(t),
		ClientFactory:     testDBClientFactory(pg),
		OperatorNamespace: moduleconfig.DefaultOperatorNS,
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.CertificateNotReady{
		Detail: "Issuer DoesNotExist; inspect Issuer odh-db-operator-system/rhai-db-client-ca",
	}))
	g.Expect(err.Error()).NotTo(ContainSubstring("not found"))
	g.Expect(pg.createdRoles).To(Equal([]string{role, postgres.ClientCertificateGroup}))
	g.Expect(pg.execSQLs).To(ContainElement(clientCertificateGroupGrantSQL(role)))
}

func TestEnsure_ClientCertificateKeepsPreviousPair(t *testing.T) {
	for _, tc := range []struct {
		name        string
		issuance    func(t *testing.T, claim *infraApi.DatabaseClaim, role string, caCert []byte, caKey *rsa.PrivateKey) *corev1.Secret
		wantCause   error
		causeDetail string
	}{
		{
			name:      "missing issuance Secret",
			wantCause: claimerrors.CertificateNotReady{},
		},
		{
			name: "empty issuance Secret",
			issuance: func(t *testing.T, claim *infraApi.DatabaseClaim, _ string, _ []byte, _ *rsa.PrivateKey) *corev1.Secret {
				t.Helper()
				return &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      dbcontroller.ClientCertificateName(claim.UID),
						Namespace: moduleconfig.DefaultOperatorNS,
					},
					Data: map[string][]byte{
						postgres.SecretKeyTLSCert: {},
						postgres.SecretKeyTLSKey:  {},
					},
				}
			},
			wantCause: claimerrors.CertificateNotReady{},
		},
		{
			name: "mismatched issuance key",
			issuance: func(t *testing.T, claim *infraApi.DatabaseClaim, role string, caCert []byte, caKey *rsa.PrivateKey) *corev1.Secret {
				t.Helper()
				certPEM, _ := tlsPairSignedBy(t, role, caCert, caKey)
				_, otherKey := tlsPairSignedBy(t, role, caCert, caKey)
				return &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      dbcontroller.ClientCertificateName(claim.UID),
						Namespace: moduleconfig.DefaultOperatorNS,
					},
					Data: map[string][]byte{
						postgres.SecretKeyTLSCert: certPEM,
						postgres.SecretKeyTLSKey:  otherKey,
					},
				}
			},
			wantCause:   claimerrors.CertificateInvalid{},
			causeDetail: "tls.crt and tls.key are not a matching pair",
		},
		{
			name: "wrong issuance CN",
			issuance: func(t *testing.T, claim *infraApi.DatabaseClaim, _ string, caCert []byte, caKey *rsa.PrivateKey) *corev1.Secret {
				t.Helper()
				certPEM, keyPEM := tlsPairSignedBy(t, "other-role", caCert, caKey)
				return &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      dbcontroller.ClientCertificateName(claim.UID),
						Namespace: moduleconfig.DefaultOperatorNS,
					},
					Data: map[string][]byte{
						postgres.SecretKeyTLSCert: certPEM,
						postgres.SecretKeyTLSKey:  keyPEM,
					},
				}
			},
			wantCause:   claimerrors.CertificateInvalid{},
			causeDetail: "certificate commonName does not match the claim role",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			claim := clientCertClaim()
			role := dbcontroller.RoleNameForClientCertificate(claim.UID)
			caCert, caKey := clientCA(t)
			certPEM, keyPEM := tlsPairSignedBy(t, role, caCert, caKey)
			issuer, caSecret := clientCAIssuerWithSecret(t, caCert)
			existing := credentialsSecretOwnedBy(t, claim.Name, claim.Namespace, claim)
			oldCfg := tlsReadyConfig(t)
			oldCfg.Host = "old-host.example"
			g.Expect(dbcontroller.ApplyClientCertificateCredentials(
				existing, oldCfg, role, certPEM, keyPEM, "analytics", claim.UID)).To(Succeed())
			existing.Data[postgres.SecretKeyPassword] = []byte("stale-password")
			existing.Data[postgres.SecretKeySSLMode] = []byte(postgres.SSLModeDisable)
			objs := []client.Object{existing, issuer, caSecret}
			if tc.issuance != nil {
				objs = append(objs, tc.issuance(t, claim, role, caCert, caKey))
			}
			pg := &trackingClient{
				cfg:       tlsReadyConfig(t),
				databases: map[string]bool{"analytics": true},
				roles:     map[string]bool{role: true},
			}
			newCfg := tlsReadyConfig(t)
			newCfg.Host = "new-host.example"

			secret, err := databaseclaim.DatabaseProvisioner{
				Client:            fakeClient(t, objs...),
				Claim:             claim,
				Provider:          externalClientAuthProvider(),
				Postgres:          pg,
				ProviderConfig:    newCfg,
				ClientFactory:     testDBClientFactory(pg),
				OperatorNamespace: moduleconfig.DefaultOperatorNS,
			}.Ensure(context.Background())

			held, ok := errors.AsType[claimerrors.PublishedClientCertificateHeld](err)
			g.Expect(ok).To(BeTrue(), "expected held error, got %v", err)
			switch tc.wantCause.(type) {
			case claimerrors.CertificateNotReady:
				_, ok = errors.AsType[claimerrors.CertificateNotReady](held.Unwrap())
			case claimerrors.CertificateInvalid:
				_, ok = errors.AsType[claimerrors.CertificateInvalid](held.Unwrap())
			default:
				ok = false
			}
			g.Expect(ok).To(BeTrue(), "unexpected hold cause %T: %v", held.Unwrap(), held.Unwrap())
			if tc.causeDetail != "" {
				g.Expect(held.Unwrap().Error()).To(ContainSubstring(tc.causeDetail))
			}
			// Login already exists: no CREATE LOGIN, but the group and GRANT still run.
			g.Expect(pg.createdRoles).To(Equal([]string{postgres.ClientCertificateGroup}))
			g.Expect(pg.execSQLs).To(ContainElement(clientCertificateGroupGrantSQL(role)))
			g.Expect(secret.Data[postgres.SecretKeyTLSCert]).To(Equal(certPEM))
			g.Expect(secret.Data[postgres.SecretKeyTLSKey]).To(Equal(keyPEM))
			g.Expect(string(secret.Data[postgres.SecretKeyHost])).To(Equal("new-host.example"))
			g.Expect(string(secret.Data[postgres.SecretKeyCA])).To(Equal(newCfg.SSLRootCert))
			g.Expect(string(secret.Data[postgres.SecretKeySSLMode])).To(Equal(postgres.SSLModeVerifyFull))
			g.Expect(secret.Data).NotTo(HaveKey(postgres.SecretKeyPassword))
		})
	}
}

func TestEnsure_ClientCertificateRejectsPairFromPreviousIssuer(t *testing.T) {
	g := NewWithT(t)
	claim := clientCertClaim()
	role := dbcontroller.RoleNameForClientCertificate(claim.UID)

	oldCA, oldKey := clientCA(t)
	oldCert, oldKeyPEM := tlsPairSignedBy(t, role, oldCA, oldKey)
	newCA, _ := clientCA(t)
	issuer, caSecret := clientCAIssuerWithSecret(t, newCA)

	issuance := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.ClientCertificateName(claim.UID),
			Namespace: moduleconfig.DefaultOperatorNS,
		},
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: oldCert,
			postgres.SecretKeyTLSKey:  oldKeyPEM,
		},
	}
	existing := credentialsSecretOwnedBy(t, claim.Name, claim.Namespace, claim)
	g.Expect(dbcontroller.ApplyClientCertificateCredentials(
		existing, tlsReadyConfig(t), role, oldCert, oldKeyPEM, "analytics", claim.UID)).To(Succeed())

	pg := &trackingClient{
		cfg:       tlsReadyConfig(t),
		databases: map[string]bool{"analytics": true},
		roles:     map[string]bool{role: true},
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:            fakeClient(t, existing, issuer, caSecret, issuance),
		Claim:             claim,
		Provider:          externalClientAuthProvider(),
		Postgres:          pg,
		ProviderConfig:    tlsReadyConfig(t),
		ClientFactory:     testDBClientFactory(pg),
		OperatorNamespace: moduleconfig.DefaultOperatorNS,
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.CertificateInvalid{
		Detail: "leaf certificate is not signed by the current issuer CA",
	}))
}

func TestEnsure_PasswordDoesNotGrantClientCertificateGroup(t *testing.T) {
	g := NewWithT(t)
	claim := sampleClaim("analytics")
	claim.UID = "550e8400-e29b-41d4-a716-446655440000"
	pg := &trackingClient{
		cfg:              providerConfig(),
		databases:        map[string]bool{"analytics": true},
		serverVersionNum: 150004,
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:            fakeClient(t),
		Claim:             claim,
		Provider:          externalClientAuthProvider(),
		Postgres:          pg,
		ProviderConfig:    providerConfig(),
		ClientFactory:     testDBClientFactory(pg),
		OperatorNamespace: moduleconfig.DefaultOperatorNS,
	}.Ensure(context.Background())

	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(pg.createdRoles).NotTo(ContainElement(postgres.ClientCertificateGroup))
	g.Expect(pg.execSQLs).NotTo(ContainElement(ContainSubstring(
		postgres.QuoteIdentifier(postgres.ClientCertificateGroup))))
}

func TestEnsure_ClientCertificateRejectsPostgreSQLBefore16(t *testing.T) {
	g := NewWithT(t)
	claim := clientCertClaim()
	caCert, _ := clientCA(t)
	issuer, caSecret := clientCAIssuerWithSecret(t, caCert)
	pg := &trackingClient{
		cfg:              tlsReadyConfig(t),
		databases:        map[string]bool{"analytics": true},
		serverVersionNum: 150004,
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client:            fakeClient(t, issuer, caSecret),
		Claim:             claim,
		Provider:          externalClientAuthProvider(),
		Postgres:          pg,
		ProviderConfig:    tlsReadyConfig(t),
		ClientFactory:     testDBClientFactory(pg),
		OperatorNamespace: moduleconfig.DefaultOperatorNS,
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.ClientCertificatePostgresVersionUnsupported{
		Version: "15.4",
		Minimum: postgres.ClientCertificateGroupMinMajor,
	}))
	g.Expect(pg.createdRoles).To(BeEmpty())
	g.Expect(pg.execSQLs).To(BeEmpty())
}

func TestEnsure_ClientCertificateChecksPublishedPairWhenReplacementIsRejected(t *testing.T) {
	for _, tc := range []struct {
		name            string
		publishedUsable bool
	}{
		{name: "published pair still works", publishedUsable: true},
		{name: "published pair is also rejected"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			claim := clientCertClaim()
			role := dbcontroller.RoleNameForClientCertificate(claim.UID)
			caCert, caKey := clientCA(t)
			previousCA, previousKey := clientCA(t)
			publishedCert, publishedKey := tlsPairSignedBy(t, role, previousCA, previousKey)
			candidateCert, candidateKey := tlsPairSignedBy(t, role, caCert, caKey)
			provider := internalClientAuthProvider()
			issuer, _ := clientCAIssuerWithSecret(t, caCert)
			trust := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Namespace: provider.Spec.Internal.Namespace,
					Name:      dbcontroller.InternalClientAuthConfigMapName(provider.Name),
					OwnerReferences: []metav1.OwnerReference{
						*metav1.NewControllerRef(provider, infraApi.GroupVersion.WithKind("DatabaseProvider")),
					},
				},
				Data: map[string]string{postgres.SecretKeyCA: string(caCert) + string(previousCA)},
			}
			publishedBlock, _ := pem.Decode(publishedCert)
			candidateBlock, _ := pem.Decode(candidateCert)
			providerCfg := tlsReadyConfig(t)
			existing := credentialsSecretOwnedBy(t, claim.Name, claim.Namespace, claim)
			g.Expect(dbcontroller.ApplyClientCertificateCredentials(
				existing, providerCfg, role, publishedCert, publishedKey, "analytics", claim.UID)).To(Succeed())
			issuance := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      dbcontroller.ClientCertificateName(claim.UID),
					Namespace: moduleconfig.DefaultOperatorNS,
				},
				Data: map[string][]byte{
					postgres.SecretKeyTLSCert: candidateCert,
					postgres.SecretKeyTLSKey:  candidateKey,
				},
			}
			pg := &trackingClient{cfg: providerCfg, databases: map[string]bool{"analytics": true}, roles: map[string]bool{role: true}}
			var attempts []string
			rejected := errors.New("certificate authentication failed")
			factory := func(_ context.Context, cfg postgres.Config) (postgres.Client, error) {
				tlsCfg := &tls.Config{}
				cfg.TLSConfigMutator(tlsCfg)
				g.Expect(tlsCfg.Certificates).To(HaveLen(1))
				leaf := tlsCfg.Certificates[0].Certificate[0]
				if bytes.Equal(leaf, candidateBlock.Bytes) {
					attempts = append(attempts, "candidate")
					return &trackingClient{pingErr: rejected}, nil
				}
				g.Expect(bytes.Equal(leaf, publishedBlock.Bytes)).To(BeTrue(), "expected the previously published certificate")
				attempts = append(attempts, "published")
				if tc.publishedUsable {
					return &trackingClient{}, nil
				}
				return &trackingClient{pingErr: rejected}, nil
			}

			secret, err := databaseclaim.DatabaseProvisioner{
				Client:            fakeClient(t, existing, issuer, trust, issuance),
				Claim:             claim,
				Provider:          provider,
				Postgres:          pg,
				ProviderConfig:    providerCfg,
				ClientFactory:     factory,
				OperatorNamespace: moduleconfig.DefaultOperatorNS,
			}.Ensure(t.Context())

			g.Expect(attempts).To(Equal([]string{"candidate", "published"}))
			if tc.publishedUsable {
				held, ok := errors.AsType[claimerrors.PublishedClientCertificateHeld](err)
				g.Expect(ok).To(BeTrue(), "expected held error, got %v", err)
				g.Expect(held.Unwrap()).To(MatchError(claimerrors.ClientCertificateLoginFailed{Cause: rejected}))
				g.Expect(secret.Data[postgres.SecretKeyTLSCert]).To(Equal(publishedCert))
				g.Expect(secret.Data[postgres.SecretKeyTLSKey]).To(Equal(publishedKey))
				return
			}
			g.Expect(err).To(MatchError(claimerrors.ClientCertificateLoginFailed{Cause: rejected}))
			g.Expect(secret).To(BeNil())
		})
	}
}

func TestEnsure_ClientCertificateUnsupportedProvider(t *testing.T) {
	g := NewWithT(t)
	claim := clientCertClaim()
	pg := &trackingClient{
		cfg:       tlsReadyConfig(t),
		databases: map[string]bool{"analytics": true},
	}

	_, err := databaseclaim.DatabaseProvisioner{
		Client: fakeClient(t),
		Claim:  claim,
		Provider: &infraApi.DatabaseProvider{
			ObjectMeta: metav1.ObjectMeta{Name: "rhai-db"},
			Spec: infraApi.DatabaseProviderSpec{
				Type:     infraApi.ProviderTypeInternal,
				Internal: &infraApi.InternalProviderSpec{TLS: &infraApi.InternalProviderTLSSpec{}},
			},
		},
		Postgres:          pg,
		ProviderConfig:    tlsReadyConfig(t),
		ClientFactory:     testDBClientFactory(pg),
		OperatorNamespace: moduleconfig.DefaultOperatorNS,
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.ClientCertificateNotSupported{
		Provider: "rhai-db",
		Detail:   "spec.internal.clientAuth is not set",
	}))
	g.Expect(pg.createdRoles).To(BeEmpty())
}

func TestEnsure_ClientCertificateRejectsUnparseableServerCA(t *testing.T) {
	g := NewWithT(t)
	claim := clientCertClaim()
	caCert, _ := clientCA(t)
	issuer, caSecret := clientCAIssuerWithSecret(t, caCert)
	pg := &trackingClient{
		cfg:       providerConfig(),
		databases: map[string]bool{"analytics": true},
	}
	cfg := providerConfig()
	cfg.SSLRootCert = "-----BEGIN CERTIFICATE-----\nca\n-----END CERTIFICATE-----"

	_, err := databaseclaim.DatabaseProvisioner{
		Client:            fakeClient(t, issuer, caSecret),
		Claim:             claim,
		Provider:          internalClientAuthProvider(),
		Postgres:          pg,
		ProviderConfig:    cfg,
		ClientFactory:     testDBClientFactory(pg),
		OperatorNamespace: moduleconfig.DefaultOperatorNS,
	}.Ensure(context.Background())

	g.Expect(err).To(MatchError(claimerrors.ClientCertificateServerTrustInvalid{Provider: "rhai-db"}))
	g.Expect(err.Error()).NotTo(ContainSubstring(cfg.SSLRootCert))
	g.Expect(pg.createdRoles).To(BeEmpty())
}

func testDBClientFactory(pg *trackingClient) postgres.ClientFactory {
	return func(_ context.Context, cfg postgres.Config) (postgres.Client, error) {
		return &trackingClient{
			cfg:                      cfg,
			databases:                pg.databases,
			roles:                    pg.roles,
			extensionAvailableByName: pg.extensionAvailableByName,
			parent:                   pg,
		}, nil
	}
}

func sampleClaim(database string) *infraApi.DatabaseClaim {
	return &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "claim-a", Namespace: "app-ns"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: "rhai-db"},
			Database: database,
			Access:   infraApi.AccessModeReadWrite,
		},
	}
}

func internalProvider() *infraApi.DatabaseProvider {
	return &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "rhai-db"},
		Spec:       infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal},
	}
}

func providerConfig() postgres.Config {
	return postgres.Config{
		Host:   "rhai-db.database-system.svc",
		Port:   5432,
		User:   "postgres",
		DBName: "postgres",
	}
}

func clientCertClaim() *infraApi.DatabaseClaim {
	claim := sampleClaim("analytics")
	claim.UID = "550e8400-e29b-41d4-a716-446655440000"
	claim.Spec.Auth = &infraApi.DatabaseClaimAuthSpec{
		Method: infraApi.DatabaseClaimAuthClientCertificate,
	}
	return claim
}

func clientCertificateGroupGrantSQL(role string) string {
	return fmt.Sprintf("GRANT %s TO %s WITH INHERIT FALSE, SET FALSE",
		postgres.QuoteIdentifier(postgres.ClientCertificateGroup),
		postgres.QuoteIdentifier(role))
}

func externalClientAuthProvider() *infraApi.DatabaseProvider {
	return &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "external"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{Name: dbcontroller.InternalClientCAIssuerName("rhai-db")},
				},
			},
		},
	}
}

func internalClientAuthProvider() *infraApi.DatabaseProvider {
	return &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "rhai-db", UID: "internal-provider-uid"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				Namespace:  "opendatahub-db",
				TLS:        &infraApi.InternalProviderTLSSpec{},
				ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
			},
		},
	}
}

func tlsReadyConfig(t *testing.T) postgres.Config {
	t.Helper()
	cfg := providerConfig()
	cert, _ := clientCA(t)
	cfg.SSLRootCert = string(cert)
	return cfg
}

func clientCAIssuerWithSecret(t *testing.T, caCertPEM []byte) (*unstructured.Unstructured, *corev1.Secret) {
	t.Helper()
	g := NewWithT(t)
	name := dbcontroller.InternalClientCAIssuerName("rhai-db")
	obj := &unstructured.Unstructured{Object: map[string]any{}}
	obj.SetGroupVersionKind(gvk.CertManagerIssuer)
	obj.SetName(name)
	obj.SetNamespace(moduleconfig.DefaultOperatorNS)
	g.Expect(unstructured.SetNestedField(obj.Object, name, "spec", "ca", "secretName")).To(Succeed())
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: moduleconfig.DefaultOperatorNS},
		Data:       map[string][]byte{postgres.SecretKeyTLSCert: caCertPEM},
	}
	return obj, secret
}

func clientCA(t *testing.T) (certPEM []byte, key *rsa.PrivateKey) {
	t.Helper()
	g := NewWithT(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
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

func tlsPairSignedBy(t *testing.T, role string, caCertPEM []byte, caKey *rsa.PrivateKey) (certPEM, keyPEM []byte) {
	t.Helper()
	g := NewWithT(t)
	block, _ := pem.Decode(caCertPEM)
	g.Expect(block).NotTo(BeNil())
	caCert, err := x509.ParseCertificate(block.Bytes)
	g.Expect(err).NotTo(HaveOccurred())
	key, err := rsa.GenerateKey(rand.Reader, 2048)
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
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return certPEM, keyPEM
}

func fakeClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	scheme := runtime.NewScheme()
	g := NewWithT(t)
	g.Expect(infraApi.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func credentialsSecretOwnedBy(t *testing.T, name, namespace string, owner metav1.Object) *corev1.Secret {
	t.Helper()
	g := NewWithT(t)
	scheme := runtime.NewScheme()
	g.Expect(infraApi.AddToScheme(scheme)).To(Succeed())
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
	ownerObj, ok := owner.(client.Object)
	g.Expect(ok).To(BeTrue())
	g.Expect(controllerutil.SetControllerReference(ownerObj, secret, scheme)).To(Succeed())
	return secret
}

type trackingClient struct {
	cfg                      postgres.Config
	pingErr                  error
	databases                map[string]bool
	roles                    map[string]bool
	createdDatabases         []string
	createdRoles             []string
	passwordSets             int
	grantedConnect           int
	grantedCreate            int
	extensionAvailableByName map[string]bool
	execSQLs                 []string
	parent                   *trackingClient
	// serverVersionNum is PostgreSQL server_version_num. Zero means 16.0.
	serverVersionNum int
}

func (t *trackingClient) root() *trackingClient {
	if t.parent != nil {
		return t.parent
	}
	return t
}

func (t *trackingClient) execSQLsContainingCreateExtension(name string) bool {
	root := t.root()
	for _, sql := range root.execSQLs {
		upper := strings.ToUpper(sql)
		if strings.Contains(upper, "CREATE EXTENSION") && strings.Contains(sql, name) {
			return true
		}
	}
	return false
}

func (t *trackingClient) Config() postgres.Config { return t.cfg }
func (t *trackingClient) Close()                  {}
func (t *trackingClient) Ping(context.Context) error {
	return t.pingErr
}

func (t *trackingClient) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	root := t.root()
	root.execSQLs = append(root.execSQLs, sql)
	if root.databases == nil {
		root.databases = map[string]bool{}
	}
	if root.roles == nil {
		root.roles = map[string]bool{}
	}
	switch {
	case strings.Contains(sql, "CREATE DATABASE"):
		name := lastQuotedIdent(sql)
		root.databases[name] = true
		root.createdDatabases = append(root.createdDatabases, name)
	case strings.Contains(sql, "CREATE ROLE"):
		name := firstQuotedIdent(sql)
		root.roles[name] = true
		root.createdRoles = append(root.createdRoles, name)
	case strings.Contains(sql, "ALTER ROLE") && strings.Contains(sql, "PASSWORD"):
		root.passwordSets++
	case strings.Contains(sql, "GRANT CONNECT ON DATABASE"):
		root.grantedConnect++
	case strings.Contains(sql, "GRANT CREATE ON DATABASE"):
		root.grantedCreate++
	}
	return pgconn.CommandTag{}, nil
}

func (t *trackingClient) Query(context.Context, string, ...any) (postgres.Rows, error) {
	return nil, fmt.Errorf("unexpected Query")
}

func (t *trackingClient) QueryRow(_ context.Context, sql string, args ...any) (pgx.Row, error) {
	root := t.root()
	if root.databases == nil {
		root.databases = map[string]bool{}
	}
	if root.roles == nil {
		root.roles = map[string]bool{}
	}
	switch {
	case strings.Contains(sql, "server_version_num"):
		version := root.serverVersionNum
		if version == 0 {
			version = 160000
		}
		return intRow{version}, nil
	case strings.Contains(sql, "pg_database"):
		name, _ := args[0].(string)
		return boolRow{root.databases[name]}, nil
	case strings.Contains(sql, "pg_roles"):
		name, _ := args[0].(string)
		return boolRow{root.roles[name]}, nil
	case strings.Contains(sql, "HAS_DATABASE_PRIVILEGE"):
		return boolRow{false}, nil
	case strings.Contains(sql, "pg_extension"):
		if names, ok := args[0].([]string); ok {
			var installed []string
			for _, name := range names {
				if root.extensionAvailableByName[name] {
					installed = append(installed, name)
				}
			}
			return namesRow{names: installed}, nil
		}
		name, _ := args[0].(string)
		installed := false
		if root.extensionAvailableByName != nil {
			installed = root.extensionAvailableByName[name]
		}
		return boolRow{installed}, nil
	default:
		return boolRow{false}, nil
	}
}

type intRow struct{ v int }

func (r intRow) Scan(dest ...any) error {
	if len(dest) != 1 {
		return fmt.Errorf("expected 1 dest")
	}
	ptr, ok := dest[0].(*int)
	if !ok {
		return fmt.Errorf("expected *int")
	}
	*ptr = r.v
	return nil
}

type boolRow struct{ v bool }

func (r boolRow) Scan(dest ...any) error {
	if len(dest) != 1 {
		return fmt.Errorf("expected 1 dest")
	}
	ptr, ok := dest[0].(*bool)
	if !ok {
		return fmt.Errorf("expected *bool")
	}
	*ptr = r.v
	return nil
}

type namesRow struct{ names []string }

func (r namesRow) Scan(dest ...any) error {
	ptr, ok := dest[0].(*[]string)
	if !ok {
		return fmt.Errorf("expected *[]string")
	}
	*ptr = append([]string(nil), r.names...)
	return nil
}

func lastQuotedIdent(sql string) string {
	start := -1
	end := -1
	for i, r := range sql {
		if r == '"' {
			if start < 0 {
				start = i + 1
			} else {
				end = i
			}
		}
	}
	if start >= 0 && end > start {
		return sql[start:end]
	}
	return ""
}

func firstQuotedIdent(sql string) string {
	start := -1
	for i, r := range sql {
		if r == '"' {
			if start < 0 {
				start = i + 1
			} else {
				return sql[start:i]
			}
		}
	}
	return ""
}
