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

package databaseclaim

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/gomega"
	fwapi "github.com/opendatahub-io/odh-platform-utilities/framework/api"
	odherrors "github.com/opendatahub-io/odh-platform-utilities/framework/controller/actions/errors"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	odhtypes "github.com/opendatahub-io/odh-platform-utilities/framework/controller/types"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	"github.com/prometheus/client_golang/prometheus/testutil"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	moduleconfig "github.com/opendatahub-io/opendatahub-db-operator/pkg/config"
	dbcontroller "github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/controller/claimerrors"
	dbmetrics "github.com/opendatahub-io/opendatahub-db-operator/pkg/metrics"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	pginstance "github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres/instance"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
	secretvalue "github.com/opendatahub-io/opendatahub-db-operator/pkg/secret"
)

func TestProvisionAction_PersistsProviderBindingBeforeEnsure(t *testing.T) {
	g := NewWithT(t)

	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "rhai-db"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				Namespace: "database-system",
			},
		},
		Status: infraApi.DatabaseProviderStatus{
			Status: fwapi.Status{
				Conditions: []fwapi.Condition{{
					Type:   "Reachable",
					Status: metav1.ConditionTrue,
				}},
			},
		},
	}
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: "rhai-db"},
			Database: "analytics",
		},
	}

	cli := fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(provider, claim).Build()
	rr := claimTestRequest(t, cli, claim)
	m := &Controller{Options: Options{cfg: &moduleconfig.Config{}}}

	err := m.provisionAction(context.Background(), rr)
	g.Expect(err).To(HaveOccurred())
	var stop odherrors.StopError
	g.Expect(errors.As(err, &stop)).To(BeTrue())
	g.Expect(stop.RequeueAfter()).To(Equal(providerBindingRequeueAfter))
	g.Expect(claim.Status.Provider).To(Equal("rhai-db"))
	provisioned := conditions.FindStatusCondition(claim, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Reason).To(Equal("ProviderBound"))
}

// TestProvisionAction_ClientFailureStaysSafeEverywhere covers the shapes a
// failed admin connection reaches: the condition messages and the value the
// reconciler returns (which the framework logs and records as an Event). The
// client projects the driver error; no caller re-renders or scrubs it.
func TestProvisionAction_ClientFailureStaysSafeEverywhere(t *testing.T) {
	g := NewWithT(t)

	const sentinel = "admin-pw-sentinel"

	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "sample-external"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Namespace: "db-admin", Name: "external-admin"},
			},
		},
		Status: infraApi.DatabaseProviderStatus{
			Status: fwapi.Status{Conditions: []fwapi.Condition{{Type: "Reachable", Status: metav1.ConditionTrue}}},
		},
	}
	adminSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-admin", Namespace: "db-admin"},
		Data: map[string][]byte{
			postgres.SecretKeyHost:     []byte("postgres.db-admin.svc"),
			postgres.SecretKeyPort:     []byte("5432"),
			postgres.SecretKeyUser:     []byte("postgres"),
			postgres.SecretKeyPassword: []byte(sentinel),
			postgres.SecretKeyDatabase: []byte("postgres"),
			postgres.SecretKeySSLMode:  []byte(postgres.SSLModeDisable),
		},
	}
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: "sample-external"},
			Database: "analytics",
		},
		Status: infraApi.DatabaseClaimStatus{Provider: "sample-external"},
	}

	cli := fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(provider, adminSecret, claim).Build()
	m := &Controller{Options: Options{
		cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
		PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
			return nil, postgres.ProjectError(
				"ping",
				fmt.Errorf("authentication failed for password %s", sentinel),
				secretvalue.FromString(sentinel),
			)
		},
	}}

	err := m.provisionAction(context.Background(), claimTestRequest(t, cli, claim))
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("[REDACTED]"))
	g.Expect(err.Error()).NotTo(ContainSubstring(sentinel))
	g.Expect(postgres.RetryClassOf(err)).To(Equal(postgres.RetryNone))

	for _, conditionType := range []string{ConditionProvisioned, ConditionTLSConfiguration} {
		condition := conditions.FindStatusCondition(claim, conditionType)
		g.Expect(condition).NotTo(BeNil(), conditionType)
		g.Expect(condition.Message).NotTo(ContainSubstring(sentinel), conditionType)
	}
}

func TestProvisionAction_ExtensionNotAvailable(t *testing.T) {
	g := NewWithT(t)

	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "sample-external"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{
					Namespace: "db-admin",
					Name:      "external-admin",
				},
			},
		},
		Status: infraApi.DatabaseProviderStatus{
			Status: fwapi.Status{
				Conditions: []fwapi.Condition{{
					Type:   "Reachable",
					Status: metav1.ConditionTrue,
				}},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-admin", Namespace: "db-admin"},
		Data: map[string][]byte{
			postgres.SecretKeyHost:     []byte("postgres.db-admin.svc"),
			postgres.SecretKeyPort:     []byte("5432"),
			postgres.SecretKeyUser:     []byte("postgres"),
			postgres.SecretKeyPassword: []byte("secret"),
			postgres.SecretKeyDatabase: []byte("postgres"),
		},
	}
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider:   infraApi.ProviderRef{Name: "sample-external"},
			Database:   "analytics",
			Extensions: []string{"vector"},
		},
		Status: infraApi.DatabaseClaimStatus{Provider: "sample-external"},
	}
	pg := &extensionProvisionPG{
		databases:          map[string]bool{"analytics": true},
		extensionAvailable: map[string]bool{"vector": false},
	}
	cli := fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(provider, secret, claim).Build()
	m := &Controller{Options: Options{
		cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
		PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
			return pg, nil
		},
	}}

	t.Cleanup(func() { dbmetrics.PruneClaimMetrics(nil) })
	dbmetrics.PruneClaimMetrics(nil)
	err := m.provisionAction(context.Background(), claimTestRequest(t, cli, claim))
	g.Expect(err).To(HaveOccurred())
	var stop odherrors.StopError
	g.Expect(errors.As(err, &stop)).To(BeTrue())
	g.Expect(stop.RequeueAfter()).To(Equal(moduleconfig.DefaultRetryInterval))
	var missingExt claimerrors.ExtensionNotAvailable
	g.Expect(errors.As(err, &missingExt)).To(BeTrue())

	provisioned := conditions.FindStatusCondition(claim, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(provisioned.Reason).To(Equal("ExtensionNotAvailable"))
	g.Expect(provisioned.Message).To(ContainSubstring("vector"))
	g.Expect(pg.execSQLsContainingCreateExtension()).To(BeFalse())
	g.Expect(testutil.GatherAndCompare(ctrlmetrics.Registry, strings.NewReader(`
# HELP dbclaim_provisioned Whether a DatabaseClaim or SchemaClaim is provisioned
# TYPE dbclaim_provisioned gauge
dbclaim_provisioned{kind="DatabaseClaim",name="analytics",namespace="app"} 0
`), "dbclaim_provisioned")).To(Succeed())
}

func TestProvisionAction_UnsupportedExtensionNeverOpensPostgres(t *testing.T) {
	g := NewWithT(t)

	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "sample-external"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{
					Namespace: "db-admin",
					Name:      "external-admin",
				},
			},
		},
		Status: infraApi.DatabaseProviderStatus{
			Status: fwapi.Status{
				Conditions: []fwapi.Condition{{
					Type:   "Reachable",
					Status: metav1.ConditionTrue,
				}},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-admin", Namespace: "db-admin"},
		Data: map[string][]byte{
			postgres.SecretKeyHost:     []byte("postgres.db-admin.svc"),
			postgres.SecretKeyPort:     []byte("5432"),
			postgres.SecretKeyUser:     []byte("postgres"),
			postgres.SecretKeyPassword: []byte("secret"),
			postgres.SecretKeyDatabase: []byte("postgres"),
		},
	}
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider:   infraApi.ProviderRef{Name: "sample-external"},
			Database:   "analytics",
			Extensions: []string{"postgis"},
		},
		Status: infraApi.DatabaseClaimStatus{Provider: "sample-external"},
	}
	cli := fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(provider, secret, claim).Build()
	factoryCalls := 0
	m := &Controller{Options: Options{
		cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
		PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
			factoryCalls++
			return nil, fmt.Errorf("factory must not be called for unsupported extensions")
		},
	}}

	err := m.provisionAction(context.Background(), claimTestRequest(t, cli, claim))
	g.Expect(err).To(HaveOccurred())
	var stop odherrors.StopError
	g.Expect(errors.As(err, &stop)).To(BeTrue())
	var unsupported claimerrors.ExtensionNotSupported
	g.Expect(errors.As(err, &unsupported)).To(BeTrue())
	g.Expect(unsupported.Extensions).To(Equal([]string{"postgis"}))
	g.Expect(factoryCalls).To(Equal(0))

	provisioned := conditions.FindStatusCondition(claim, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(provisioned.Reason).To(Equal("ExtensionNotSupported"))
	g.Expect(provisioned.Message).To(ContainSubstring(`extension "postgis" is not supported`))
}

func TestSchemaClaimAPIUnavailable(t *testing.T) {
	g := NewWithT(t)
	schemaclaimGVK := schema.GroupVersionKind{
		Group:   infraApi.GroupName,
		Version: "v1alpha1",
		Kind:    "SchemaClaim",
	}

	g.Expect(schemaClaimAPIUnavailable(&meta.NoKindMatchError{GroupKind: schemaclaimGVK.GroupKind()})).
		To(BeTrue(), "NoKindMatchError means the SchemaClaim CRD is absent")
	g.Expect(schemaClaimAPIUnavailable(apierrors.NewNotFound(
		schema.GroupResource{Group: infraApi.GroupName, Resource: "schemaclaims"},
		"",
	))).To(BeTrue(), "NotFound is returned by some discovery paths when the API is missing")
	g.Expect(schemaClaimAPIUnavailable(fmt.Errorf(
		"listing schemaclaims: %w",
		apierrors.NewNotFound(schema.GroupResource{Group: infraApi.GroupName, Resource: "schemaclaims"}, ""),
	))).To(BeTrue(), "wrapped NotFound must unwrap so cleanup is not stuck")
	g.Expect(schemaClaimAPIUnavailable(errors.New("failed to get API group resources"))).
		To(BeFalse(), "English discovery wording alone is not a typed unavailable signal")
	g.Expect(schemaClaimAPIUnavailable(errors.New("Unauthorized"))).To(BeFalse())
	g.Expect(schemaClaimAPIUnavailable(apierrors.NewForbidden(
		schema.GroupResource{Group: infraApi.GroupName, Resource: "schemaclaims"},
		"",
		errors.New("no RBAC"),
	))).To(BeFalse(), "Forbidden is a real misconfiguration and should retry")
}

func TestProvisionAction_InternalClientCertificateWaitsForCurrentProviderReadiness(t *testing.T) {
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "rhai-db", Generation: 2},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				Namespace:  "database-system",
				TLS:        &infraApi.InternalProviderTLSSpec{},
				ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
			},
		},
		Status: infraApi.DatabaseProviderStatus{
			Status: fwapi.Status{
				Conditions: []fwapi.Condition{{
					Type:   "Reachable",
					Status: metav1.ConditionTrue,
				}, {
					Type: dbcontroller.ConditionClientAuthReady,
				}},
			},
		},
	}
	issuer := &unstructured.Unstructured{Object: map[string]any{}}
	issuer.SetGroupVersionKind(gvk.CertManagerIssuer)
	issuer.SetName(dbcontroller.InternalClientCAIssuerName(provider.Name))
	issuer.SetNamespace("odh-db-operator-system")
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: "claim-uid"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: "rhai-db"},
			Database: "analytics",
			Auth:     &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
		Status: infraApi.DatabaseClaimStatus{Provider: "rhai-db"},
	}
	issuance := ownerlessIssuanceSecret(claim)

	for _, tc := range []struct {
		name               string
		observedGeneration int64
		loginStatus        metav1.ConditionStatus
		loginReason        string
		wantReason         string
	}{
		{"stale readiness", 1, metav1.ConditionTrue, "ClientAuthConfigured", dbcontroller.ReasonClientAuthNotReady},
		{"current server version is unsupported", 2, metav1.ConditionFalse,
			dbcontroller.ReasonClientCertificatePostgresVersionUnsupported, dbcontroller.ReasonClientCertificatePostgresVersionUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			currentProvider := provider.DeepCopy()
			login := &currentProvider.Status.Conditions[1]
			login.ObservedGeneration = tc.observedGeneration
			login.Status = tc.loginStatus
			login.Reason = tc.loginReason
			currentClaim := claim.DeepCopy()
			cli := fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(currentProvider, issuer, issuance, currentClaim).Build()
			factoryCalls := 0
			rr := claimTestRequest(t, cli, currentClaim)
			m := &Controller{Options: Options{
				cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
				PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
					factoryCalls++
					return nil, fmt.Errorf("must not open PostgreSQL for Internal ClientCertificate")
				},
			}}
			err := m.provisionAction(t.Context(), rr)
			g.Expect(err).To(HaveOccurred())
			var stop odherrors.StopError
			g.Expect(errors.As(err, &stop)).To(BeTrue())
			g.Expect(stop.RequeueAfter()).To(BeNumerically(">", 0))
			g.Expect(factoryCalls).To(Equal(0))
			g.Expect(rr.Resources).To(BeEmpty())
			provisioned := conditions.FindStatusCondition(currentClaim, ConditionProvisioned)
			g.Expect(provisioned).NotTo(BeNil())
			g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(provisioned.Reason).To(Equal(tc.wantReason))
		})
	}
}

func TestProvisionAction_CertManagerUnavailable(t *testing.T) {
	g := NewWithT(t)

	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Namespace: "db-admin", Name: "external-admin"},
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{Name: "pg-client-ca"},
				},
			},
		},
		Status: infraApi.DatabaseProviderStatus{
			Status: fwapi.Status{
				Conditions: []fwapi.Condition{{
					Type:   "Reachable",
					Status: metav1.ConditionTrue,
				}},
			},
		},
	}
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: "claim-uid"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: "shared-pg"},
			Database: "analytics",
			Auth:     &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
		Status: infraApi.DatabaseClaimStatus{Provider: "shared-pg"},
	}

	cli := fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(provider, claim).Build()
	m := &Controller{Options: Options{
		cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
	}}

	err := m.provisionAction(context.Background(), claimTestRequest(t, cli, claim))
	g.Expect(err).To(HaveOccurred())
	var stop odherrors.StopError
	g.Expect(errors.As(err, &stop)).To(BeTrue())
	g.Expect(stop.RequeueAfter()).To(Equal(m.retryInterval()))
	provisioned := conditions.FindStatusCondition(claim, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonCertManagerUnavailable))
}

func TestFinishClientCertificateProvision_PostgreSQLBefore16(t *testing.T) {
	g := NewWithT(t)
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: "claim-uid"},
		Spec: infraApi.DatabaseClaimSpec{
			Auth: &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
	}
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg"},
		Spec:       infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeExternal},
	}
	cli := fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(claim).Build()
	rr := claimTestRequest(t, cli, claim)
	m := &Controller{Options: Options{
		cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
	}}

	err := m.finishClientCertificateProvision(t.Context(), rr, claim, provider, claimerrors.ClientCertificatePostgresVersionUnsupported{
		Version: "15.4",
		Minimum: postgres.ClientCertificateGroupMinMajor,
	})
	g.Expect(err).To(HaveOccurred())
	var stop odherrors.StopError
	g.Expect(errors.As(err, &stop)).To(BeTrue())
	g.Expect(stop.RequeueAfter()).To(Equal(m.retryInterval()))
	g.Expect(rr.Resources).To(BeEmpty())
	provisioned := conditions.FindStatusCondition(claim, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonClientCertificatePostgresVersionUnsupported))
	g.Expect(provisioned.Message).To(ContainSubstring("PostgreSQL 16 or newer"))
	g.Expect(provisioned.Message).To(ContainSubstring("15.4"))
}

func TestFinishHeldClientCertificateProvision(t *testing.T) {
	g := NewWithT(t)
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: "claim-uid"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: "shared-pg"},
			Database: "analytics",
			Auth:     &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
		Status: infraApi.DatabaseClaimStatus{Provider: "shared-pg"},
	}
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Namespace: "db-admin", Name: "external-admin"},
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{Name: "pg-client-ca"},
				},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: claim.Name, Namespace: claim.Namespace},
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: []byte("kept-cert"),
			postgres.SecretKeyTLSKey:  []byte("kept-key"),
			postgres.SecretKeyUser:    []byte("role"),
		},
	}
	cli := fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(claim).Build()
	rr := claimTestRequest(t, cli, claim)
	m := &Controller{Options: Options{
		cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
	}}
	provisioner := DatabaseProvisioner{
		Claim:             claim,
		Provider:          provider,
		ProviderConfig:    postgres.Config{Host: "postgres.example", Port: 5432, SSLRootCert: "server-ca"},
		OperatorNamespace: "odh-db-operator-system",
	}
	held := claimerrors.PublishedClientCertificateHeld{
		Cause: claimerrors.CertificateNotReady{Detail: "issuance Secret is empty"},
	}

	err := m.finishHeldClientCertificateProvision(t.Context(), rr, claim, provider, provisioner, secret, held)
	g.Expect(err).To(HaveOccurred())
	var requeue odherrors.RequeueAfterError
	g.Expect(errors.As(err, &requeue)).To(BeTrue())
	g.Expect(requeue.After).To(Equal(m.retryInterval()))
	g.Expect(rr.Resources).To(HaveLen(2))
	var sawSecret, sawCertificate bool
	for i := range rr.Resources {
		resource := &rr.Resources[i]
		switch resource.GroupVersionKind() {
		case gvk.Secret:
			sawSecret = true
			data, _, err := unstructured.NestedStringMap(resource.Object, "data")
			g.Expect(err).NotTo(HaveOccurred())
			// Secret data is base64-encoded once converted to unstructured.
			g.Expect(data).To(HaveKey(postgres.SecretKeyTLSCert))
			g.Expect(data).To(HaveKey(postgres.SecretKeyTLSKey))
		case gvk.CertManagerCertificate:
			sawCertificate = true
			g.Expect(resource.GetName()).To(Equal(dbcontroller.ClientCertificateName(claim.UID)))
			g.Expect(resource.GetNamespace()).To(Equal("odh-db-operator-system"))
		}
	}
	g.Expect(sawSecret).To(BeTrue())
	g.Expect(sawCertificate).To(BeTrue())
	g.Expect(claim.Status.Connection.SecretRef.Name).To(Equal(claim.Name))
	g.Expect(claim.Status.Connection.Host).To(Equal("postgres.example"))
	provisioned := conditions.FindStatusCondition(claim, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonUserProvisioned))
	g.Expect(provisioned.Message).To(ContainSubstring("still connect while issuance is blocked"))
	g.Expect(provisioned.Message).To(ContainSubstring("issuance Secret is empty"))
}

func TestFinishHeldClientCertificateProvision_MarksHoldBeforeCertificateError(t *testing.T) {
	g := NewWithT(t)
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: "claim-uid"},
		Spec: infraApi.DatabaseClaimSpec{
			Provider: infraApi.ProviderRef{Name: "internal"},
			Database: "analytics",
			Auth:     &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
		Status: infraApi.DatabaseClaimStatus{Provider: "internal"},
	}
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "internal", UID: "provider-uid"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				TLS:        &infraApi.InternalProviderTLSSpec{},
				ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
			},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: claim.Name, Namespace: claim.Namespace},
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: []byte("kept-cert"),
			postgres.SecretKeyTLSKey:  []byte("kept-key"),
			postgres.SecretKeyUser:    []byte("role"),
		},
	}
	scheme := claimTestScheme(t)
	g.Expect(appsv1.AddToScheme(scheme)).To(Succeed())
	base := fake.NewClientBuilder().WithScheme(scheme).WithObjects(claim).Build()
	forbidden := apierrors.NewForbidden(
		schema.GroupResource{Resource: "configmaps"},
		dbcontroller.InternalClientAuthConfigMapName(provider.Name),
		errors.New("cannot read client CA"),
	)
	cli := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok &&
				key.Name == dbcontroller.InternalClientAuthConfigMapName(provider.Name) {
				return forbidden
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	rr := claimTestRequest(t, cli, claim)
	m := &Controller{Options: Options{
		cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
	}}
	provisioner := DatabaseProvisioner{
		Claim:             claim,
		Provider:          provider,
		ProviderConfig:    postgres.Config{Host: "postgres.example", Port: 5432, SSLRootCert: "server-ca"},
		OperatorNamespace: "odh-db-operator-system",
	}
	held := claimerrors.PublishedClientCertificateHeld{
		Cause: claimerrors.CertificateNotReady{Detail: "issuance Secret is empty"},
	}

	err := m.finishHeldClientCertificateProvision(t.Context(), rr, claim, provider, provisioner, secret, held)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("reading Internal client CA configuration"))
	g.Expect(err.Error()).To(ContainSubstring("forbidden"))
	var requeue odherrors.RequeueAfterError
	g.Expect(errors.As(err, &requeue)).To(BeFalse(), "certificate apply errors must requeue with framework backoff")

	g.Expect(rr.Resources).To(HaveLen(1), "Secret stays queued; Certificate apply did not run")
	g.Expect(rr.Resources[0].GroupVersionKind()).To(Equal(gvk.Secret))
	g.Expect(claim.Status.Connection.SecretRef.Name).To(Equal(claim.Name))
	g.Expect(claim.Status.Connection.Host).To(Equal("postgres.example"))
	provisioned := conditions.FindStatusCondition(claim, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonUserProvisioned))
	g.Expect(provisioned.Message).To(ContainSubstring("still connect while issuance is blocked"))
	g.Expect(provisioned.Message).To(ContainSubstring("issuance Secret is empty"))
}

func TestAddClientCertificateWaitsForInternalCARollout(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "internal", UID: "provider-uid"},
		Spec: infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal, Internal: &infraApi.InternalProviderSpec{
			TLS: &infraApi.InternalProviderTLSSpec{}, ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
		}},
	}
	claim := &infraApi.DatabaseClaim{ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: "claim-uid"}}
	cfg := &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"}
	trust, config := pginstance.ClientAuthConfig(cfg.OperatorNamespace, dbcontroller.InternalClientAuthConfigMapName(provider.Name), []byte("new CA"))
	trust.Annotations = map[string]string{dbcontroller.InternalClientCARevisionAnnotation: "new-ca"}
	sts := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: provider.Name, Namespace: trust.Namespace, Generation: 2},
		Status: appsv1.StatefulSetStatus{
			ObservedGeneration: 1, CurrentRevision: "previous", UpdateRevision: "previous", UpdatedReplicas: 1, ReadyReplicas: 1,
		},
	}
	sts.Spec.Template.Annotations = map[string]string{pginstance.ClientAuthConfigHashAnnotation: config.ConfigHash}
	scheme := claimTestScheme(t)
	g.Expect(appsv1.AddToScheme(scheme)).To(Succeed())
	g.Expect(controllerutil.SetControllerReference(provider, trust, scheme)).To(Succeed())
	cli := fake.NewClientBuilder().WithScheme(scheme).WithObjects(trust, sts).WithStatusSubresource(sts).Build()
	m := NewController(cfg)
	rr := claimTestRequest(t, cli, claim)
	g.Expect(m.addClientCertificate(ctx, rr, claim, provider)).To(Succeed())
	g.Expect(rr.Resources).To(BeEmpty(), "wait for PostgreSQL to load the replacement trust")

	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(sts), sts)).To(Succeed())
	sts.Status.ObservedGeneration = sts.Generation
	sts.Status.CurrentRevision = "deployed"
	sts.Status.UpdateRevision = "deployed"
	g.Expect(cli.Status().Update(ctx, sts)).To(Succeed())
	g.Expect(m.addClientCertificate(ctx, rr, claim, provider)).To(Succeed())
	g.Expect(rr.Resources).To(HaveLen(1))
	cert := rr.Resources[0]
	g.Expect(cert.GetName()).To(Equal(dbcontroller.ClientCertificateName(claim.UID)))
	uris, _, err := unstructured.NestedStringSlice(cert.Object, "spec", "uris")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(uris).To(ConsistOf("urn:opendatahub:databaseclaim:claim-uid", "urn:opendatahub:client-ca:new-ca"))

	g.Expect(cli.Delete(ctx, trust)).To(Succeed())
	rr = claimTestRequest(t, cli, claim)
	g.Expect(m.addClientCertificate(ctx, rr, claim, provider)).To(Succeed())
	g.Expect(rr.Resources).To(BeEmpty(), "wait for the provider to rebuild the trust before changing the Certificate")
}

func TestStopClientCertificate_ReportsUnclassifiedError(t *testing.T) {
	g := NewWithT(t)
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "analytics", Namespace: "app", UID: "claim-uid"},
		Spec: infraApi.DatabaseClaimSpec{
			Auth: &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
	}
	cli := fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(claim).Build()
	rr := claimTestRequest(t, cli, claim)
	m := &Controller{Options: Options{
		cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
	}}

	lookupErr := fmt.Errorf("checking cert-manager availability: forbidden")
	err := m.stopClientCertificate(rr, lookupErr)
	g.Expect(err).To(MatchError(lookupErr))
	provisioned := conditions.FindStatusCondition(claim, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(provisioned.Message).To(ContainSubstring("forbidden"))
}

func TestCleanupAction_DeletesCredentialsSecret(t *testing.T) {
	g := NewWithT(t)
	claim, provider, adminSecret := cleanupFixtures()
	credSecret := ownedCredentialsSecret(t, claim)
	cli := fakeCleanupClient(t, provider, adminSecret, claim, credSecret)

	t.Cleanup(func() { dbmetrics.PruneClaimMetrics(nil) })
	dbmetrics.PruneClaimMetrics(nil)
	dbmetrics.SetClaimProvisioned(infraApi.DatabaseClaimKind, claim.Namespace, claim.Name, true)

	err := newCleanupController(&cleanupPG{databases: map[string]bool{"analytics": true}}).cleanupAction(
		context.Background(),
		claimTestRequest(t, cli, claim),
	)
	g.Expect(err).NotTo(HaveOccurred())

	got := &corev1.Secret{}
	err = cli.Get(context.Background(), client.ObjectKeyFromObject(credSecret), got)
	g.Expect(err).To(HaveOccurred())
	g.Expect(client.IgnoreNotFound(err)).To(Succeed())
	g.Expect(testutil.GatherAndCount(ctrlmetrics.Registry, "dbclaim_provisioned")).To(Equal(0))
}

func TestCleanupAction_EmptyProviderStillDeletesCredentialsSecret(t *testing.T) {
	g := NewWithT(t)
	claim, _, _ := cleanupFixtures()
	claim.Status.Provider = ""
	credSecret := ownedCredentialsSecret(t, claim)
	cli := fakeCleanupClient(t, claim, credSecret)

	t.Cleanup(func() { dbmetrics.PruneClaimMetrics(nil) })
	dbmetrics.PruneClaimMetrics(nil)
	dbmetrics.SetClaimProvisioned(infraApi.DatabaseClaimKind, claim.Namespace, claim.Name, false)

	err := newCleanupController(&cleanupPG{}).cleanupAction(
		context.Background(),
		claimTestRequest(t, cli, claim),
	)
	g.Expect(err).NotTo(HaveOccurred())

	got := &corev1.Secret{}
	err = cli.Get(context.Background(), client.ObjectKeyFromObject(credSecret), got)
	g.Expect(client.IgnoreNotFound(err)).To(Succeed())
	g.Expect(testutil.GatherAndCount(ctrlmetrics.Registry, "dbclaim_provisioned")).To(Equal(0))
}

func TestCleanupAction_DeletesStampedSecretWithStrippedOwnerRef(t *testing.T) {
	g := NewWithT(t)
	claim, provider, adminSecret := cleanupFixtures()
	role := dbcontroller.RoleNameFor(claim.Namespace, claim.Name)
	credSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      dbcontroller.SecretNameForDatabaseClaim(claim),
		Namespace: claim.Namespace,
	}}
	dbcontroller.ApplyClaimCredentials(credSecret, postgres.Config{}, role, secretvalue.FromString("pw"), "analytics", claim.UID)
	cli := fakeCleanupClient(t, provider, adminSecret, claim, credSecret)

	err := newCleanupController(&cleanupPG{databases: map[string]bool{"analytics": true}}).cleanupAction(
		context.Background(),
		claimTestRequest(t, cli, claim),
	)
	g.Expect(err).NotTo(HaveOccurred())

	got := &corev1.Secret{}
	err = cli.Get(context.Background(), client.ObjectKeyFromObject(credSecret), got)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"a stamp-verified ownerless Secret must be cleaned up, got: %v", err)
}

func TestCleanupAction_SkipsForeignOwnedSecretWithForgedStamp(t *testing.T) {
	g := NewWithT(t)
	claim, provider, adminSecret := cleanupFixtures()
	// A Secret controller-owned by a different claim, carrying a stamp forged
	// for this claim: the claim UID is public, the role derivable, and the
	// password readable, so an actor with Secret-write can produce it. The
	// ownership rule must reject it regardless of the stamp.
	role := dbcontroller.RoleNameFor(claim.Namespace, claim.Name)
	controller := true
	credSecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name:      dbcontroller.SecretNameForDatabaseClaim(claim),
		Namespace: claim.Namespace,
		OwnerReferences: []metav1.OwnerReference{{
			APIVersion: infraApi.GroupVersion.String(),
			Kind:       infraApi.SchemaClaimKind,
			Name:       "sc-claim-a",
			UID:        types.UID("schemaclaim-uid"),
			Controller: &controller,
		}},
	}}
	dbcontroller.ApplyClaimCredentials(credSecret, postgres.Config{}, role, secretvalue.FromString("forged-pw"), "analytics", claim.UID)
	cli := fakeCleanupClient(t, provider, adminSecret, claim, credSecret)

	err := newCleanupController(&cleanupPG{databases: map[string]bool{"analytics": true}}).cleanupAction(
		context.Background(),
		claimTestRequest(t, cli, claim),
	)
	g.Expect(err).NotTo(HaveOccurred())

	got := &corev1.Secret{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(credSecret), got)).To(Succeed(),
		"a Secret owned by another controller must never be deleted, forged stamp or not")
}

func TestCleanupAction_DeletesClientCertificate(t *testing.T) {
	g := NewWithT(t)
	claim, provider, adminSecret := cleanupFixtures()
	claim.Spec.Auth = &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate}
	provider.Spec.Internal.TLS = &infraApi.InternalProviderTLSSpec{}
	provider.Spec.Internal.ClientAuth = &infraApi.InternalProviderClientAuthSpec{}
	cert := dbcontroller.DesiredClientCertificate(claim, dbcontroller.ClientCertificateIssuer{
		Namespace: "odh-db-operator-system",
		IssuerRef: infraApi.CertManagerIssuerRef{Name: "rhai-db-client-ca"},
	})
	issuance := ownerlessIssuanceSecret(claim)
	credSecret := ownedCredentialsSecret(t, claim)
	cli := fakeCleanupClient(t, provider, adminSecret, claim, credSecret, cert, issuance)

	err := newCleanupController(&cleanupPG{databases: map[string]bool{"analytics": true}}).cleanupAction(
		context.Background(),
		claimTestRequest(t, cli, claim),
	)
	g.Expect(err).NotTo(HaveOccurred())

	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(cert.GroupVersionKind())
	err = cli.Get(context.Background(), client.ObjectKeyFromObject(cert), got)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "issuance Certificate must be deleted, got: %v", err)
	secret := &corev1.Secret{}
	err = cli.Get(context.Background(), client.ObjectKeyFromObject(issuance), secret)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "ownerless issuance Secret must be deleted, got: %v", err)
	err = cli.Get(context.Background(), client.ObjectKeyFromObject(credSecret), secret)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "credentials Secret must still be deleted, got: %v", err)
}

func TestCleanupAction_DropRoleFailureKeepsCertificateAndReportsStatus(t *testing.T) {
	g := NewWithT(t)
	claim, provider, adminSecret := cleanupFixtures()
	claim.Spec.Auth = &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate}
	provider.Spec.Internal.TLS = &infraApi.InternalProviderTLSSpec{}
	provider.Spec.Internal.ClientAuth = &infraApi.InternalProviderClientAuthSpec{}
	role := dbcontroller.RoleNameForClientCertificate(claim.UID)
	cert := dbcontroller.DesiredClientCertificate(claim, dbcontroller.ClientCertificateIssuer{
		Namespace: "odh-db-operator-system",
		IssuerRef: infraApi.CertManagerIssuerRef{Name: "rhai-db-client-ca"},
	})
	issuance := ownerlessIssuanceSecret(claim)
	credSecret := ownedCredentialsSecret(t, claim)
	cli := fake.NewClientBuilder().
		WithScheme(claimTestScheme(t)).
		WithObjects(provider, adminSecret, claim, credSecret, cert, issuance).
		WithStatusSubresource(claim).
		Build()
	dropErr := errors.New("permission denied to drop role")
	pg := &cleanupPG{
		databases:   map[string]bool{"analytics": true},
		roles:       map[string]bool{role: true},
		dropRoleErr: dropErr,
	}
	rr := claimTestRequest(t, cli, claim)

	err := newCleanupController(pg).cleanupAction(context.Background(), rr)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("dropping role"))
	g.Expect(err.Error()).To(ContainSubstring(dropErr.Error()))
	g.Expect(pg.droppedRoles).To(BeEmpty())

	gotCert := &unstructured.Unstructured{}
	gotCert.SetGroupVersionKind(cert.GroupVersionKind())
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(cert), gotCert)).To(Succeed(),
		"Certificate must remain while DropRole fails")
	gotIssuance := &corev1.Secret{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(issuance), gotIssuance)).To(Succeed(),
		"issuance Secret must remain while DropRole fails")
	gotCred := &corev1.Secret{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(credSecret), gotCred)).To(Succeed(),
		"claim Secret must remain while DropRole fails")

	fresh := &infraApi.DatabaseClaim{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(claim), fresh)).To(Succeed())
	provisioned := conditions.FindStatusCondition(fresh, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonClaimCleanupFailed))
	g.Expect(provisioned.Message).To(ContainSubstring(dropErr.Error()))
}

func TestCleanupAction_SecretDeleteForbiddenReportsClaimCleanupFailed(t *testing.T) {
	g := NewWithT(t)
	claim, provider, adminSecret := cleanupFixtures()
	controllerutil.AddFinalizer(claim, FinalizerName)
	role := dbcontroller.RoleNameForDatabaseClaim(claim)
	credSecret := ownedCredentialsSecret(t, claim)
	base := fake.NewClientBuilder().
		WithScheme(claimTestScheme(t)).
		WithObjects(provider, adminSecret, claim, credSecret).
		WithStatusSubresource(claim).
		Build()
	forbidden := apierrors.NewForbidden(
		schema.GroupResource{Resource: "secrets"},
		credSecret.Name,
		errors.New("cannot delete secrets"),
	)
	cli := interceptor.NewClient(base, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if secret, ok := obj.(*corev1.Secret); ok &&
				secret.Namespace == credSecret.Namespace && secret.Name == credSecret.Name {
				return forbidden
			}
			return c.Delete(ctx, obj, opts...)
		},
	})
	pg := &cleanupPG{
		databases: map[string]bool{"analytics": true},
		roles:     map[string]bool{role: true},
	}
	rr := claimTestRequest(t, cli, claim)

	t.Cleanup(func() { dbmetrics.PruneClaimMetrics(nil) })
	dbmetrics.PruneClaimMetrics(nil)
	dbmetrics.SetClaimProvisioned(infraApi.DatabaseClaimKind, claim.Namespace, claim.Name, true)

	err := newCleanupController(pg).cleanupAction(context.Background(), rr)
	g.Expect(err).To(HaveOccurred())
	g.Expect(err.Error()).To(ContainSubstring("deleting credentials Secret"))
	g.Expect(err.Error()).To(ContainSubstring("forbidden"))
	g.Expect(pg.droppedRoles).To(Equal([]string{role}), "role drop must succeed before Secret cleanup fails")

	fresh := &infraApi.DatabaseClaim{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(claim), fresh)).To(Succeed())
	g.Expect(controllerutil.ContainsFinalizer(fresh, FinalizerName)).To(BeTrue(),
		"cleanup must keep the finalizer while credentials Secret deletion fails")
	provisioned := conditions.FindStatusCondition(fresh, ConditionProvisioned)
	g.Expect(provisioned).NotTo(BeNil())
	g.Expect(provisioned.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(provisioned.Reason).To(Equal(dbcontroller.ReasonClaimCleanupFailed))
	g.Expect(provisioned.Message).To(ContainSubstring("deleting credentials Secret"))
	g.Expect(testutil.GatherAndCount(ctrlmetrics.Registry, "dbclaim_provisioned")).To(Equal(0),
		"cleanup failure status must not recreate the deleted provisioned series")
}

func TestCleanupAction_DeletesOwnerlessIssuanceSecretWhenCertificateGone(t *testing.T) {
	g := NewWithT(t)
	claim, provider, adminSecret := cleanupFixtures()
	claim.Spec.Auth = &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate}
	provider.Spec.Internal.TLS = &infraApi.InternalProviderTLSSpec{}
	provider.Spec.Internal.ClientAuth = &infraApi.InternalProviderClientAuthSpec{}
	issuance := ownerlessIssuanceSecret(claim)
	cli := fakeCleanupClient(t, provider, adminSecret, claim, issuance)

	err := newCleanupController(&cleanupPG{databases: map[string]bool{"analytics": true}}).cleanupAction(
		context.Background(),
		claimTestRequest(t, cli, claim),
	)
	g.Expect(err).NotTo(HaveOccurred())

	secret := &corev1.Secret{}
	err = cli.Get(context.Background(), client.ObjectKeyFromObject(issuance), secret)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"issuance Secret with no ownerRef must be deleted after the Certificate is already gone, got: %v", err)
}

func TestCleanupAction_DeletesClientCertificateAfterClientAuthRemoved(t *testing.T) {
	g := NewWithT(t)
	claim, provider, adminSecret := cleanupFixtures()
	claim.Spec.Auth = &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate}
	cert := dbcontroller.DesiredClientCertificate(claim, dbcontroller.ClientCertificateIssuer{
		Namespace: "odh-db-operator-system",
		IssuerRef: infraApi.CertManagerIssuerRef{Name: "rhai-db-client-ca"},
	})
	cli := fakeCleanupClient(t, provider, adminSecret, claim, cert)

	err := newCleanupController(&cleanupPG{databases: map[string]bool{"analytics": true}}).cleanupAction(
		context.Background(),
		claimTestRequest(t, cli, claim),
	)
	g.Expect(err).NotTo(HaveOccurred())

	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(cert.GroupVersionKind())
	err = cli.Get(context.Background(), client.ObjectKeyFromObject(cert), got)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
		"Certificate in the operator namespace must be deleted after clientAuth is removed, got: %v", err)
}

func TestCleanupAction_SkipsCredentialsSecretOwnedByOtherClaim(t *testing.T) {
	g := NewWithT(t)
	claim, provider, adminSecret := cleanupFixtures()
	controller := true
	credSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.SecretNameForDatabaseClaim(claim),
			Namespace: claim.Namespace,
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: infraApi.GroupVersion.String(),
				Kind:       infraApi.SchemaClaimKind,
				Name:       "foo",
				UID:        types.UID("other-claim-uid"),
				Controller: &controller,
			}},
		},
	}
	cli := fakeCleanupClient(t, provider, adminSecret, claim, credSecret)

	err := newCleanupController(&cleanupPG{databases: map[string]bool{"analytics": true}}).cleanupAction(
		context.Background(),
		claimTestRequest(t, cli, claim),
	)
	g.Expect(err).NotTo(HaveOccurred())

	got := &corev1.Secret{}
	g.Expect(cli.Get(context.Background(), client.ObjectKeyFromObject(credSecret), got)).To(Succeed())
}

type extensionProvisionPG struct {
	databases          map[string]bool
	extensionAvailable map[string]bool
	execSQLs           []string
}

func (p *extensionProvisionPG) Config() postgres.Config { return postgres.Config{} }
func (p *extensionProvisionPG) Close()                  {}
func (p *extensionProvisionPG) Ping(context.Context) error {
	return nil
}

func (p *extensionProvisionPG) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	p.execSQLs = append(p.execSQLs, sql)
	return pgconn.CommandTag{}, nil
}

func (p *extensionProvisionPG) Query(context.Context, string, ...any) (postgres.Rows, error) {
	return nil, fmt.Errorf("unexpected Query")
}

func (p *extensionProvisionPG) QueryRow(_ context.Context, query string, args ...any) (pgx.Row, error) {
	if p.databases == nil {
		p.databases = map[string]bool{}
	}
	switch {
	case strings.Contains(query, "pg_database"):
		name, _ := args[0].(string)
		return extensionBoolRow{p.databases[name]}, nil
	case strings.Contains(query, "pg_extension"):
		if names, ok := args[0].([]string); ok {
			var installed []string
			for _, name := range names {
				if p.extensionAvailable[name] {
					installed = append(installed, name)
				}
			}
			return extensionNamesRow{names: installed}, nil
		}
		name, _ := args[0].(string)
		installed := false
		if p.extensionAvailable != nil {
			installed = p.extensionAvailable[name]
		}
		return extensionBoolRow{installed}, nil
	default:
		return extensionBoolRow{false}, nil
	}
}

type extensionNamesRow struct{ names []string }

func (r extensionNamesRow) Scan(dest ...any) error {
	ptr, ok := dest[0].(*[]string)
	if !ok {
		return fmt.Errorf("expected *[]string")
	}
	*ptr = append([]string(nil), r.names...)
	return nil
}

func (p *extensionProvisionPG) execSQLsContainingCreateExtension() bool {
	for _, sql := range p.execSQLs {
		if strings.Contains(strings.ToUpper(sql), "CREATE EXTENSION") {
			return true
		}
	}
	return false
}

type extensionBoolRow struct{ v bool }

func (r extensionBoolRow) Scan(dest ...any) error {
	ptr, ok := dest[0].(*bool)
	if !ok {
		return fmt.Errorf("expected *bool")
	}
	*ptr = r.v
	return nil
}

func claimTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	g := NewWithT(t)
	g.Expect(corev1.AddToScheme(scheme)).To(Succeed())
	g.Expect(infraApi.AddToScheme(scheme)).To(Succeed())
	return scheme
}

func claimTestRequest(t *testing.T, cli client.Client, claim *infraApi.DatabaseClaim) *odhtypes.ReconciliationRequest {
	t.Helper()
	aggregator, err := conditions.NewAggregator(
		fwapi.ConditionTypeReady,
		conditions.Dependent(fwapi.ConditionType(ConditionProvisioned), conditions.HealthyWhenTrue),
		conditions.Dependent(fwapi.ConditionType(ConditionTLSConfiguration), conditions.HealthyWhenTrue),
	)
	if err != nil {
		t.Fatal(err)
	}
	return &odhtypes.ReconciliationRequest{
		Client:     cli,
		Conditions: conditions.NewManager(claim, aggregator),
		Instance:   claim,
	}
}

func newCleanupController(pg *cleanupPG) *Controller {
	return &Controller{Options: Options{
		cfg: &moduleconfig.Config{OperatorNamespace: "odh-db-operator-system"},
		PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
			return pg, nil
		},
	}}
}

func cleanupFixtures() (*infraApi.DatabaseClaim, *infraApi.DatabaseProvider, *corev1.Secret) {
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "rhai-db"},
		Spec: infraApi.DatabaseProviderSpec{
			Type:     infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{Namespace: "database-system"},
		},
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.InternalAdminSecretName(provider.Name),
			Namespace: "database-system",
		},
		Data: map[string][]byte{
			postgres.SecretKeyHost:     []byte("rhai-db.database-system.svc"),
			postgres.SecretKeyPort:     []byte("5432"),
			postgres.SecretKeyUser:     []byte("postgres"),
			postgres.SecretKeyPassword: []byte("postgres"),
			postgres.SecretKeyDatabase: []byte("postgres"),
		},
	}
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "analytics",
			Namespace: "app",
			UID:       types.UID("database-claim-uid"),
		},
		Spec: infraApi.DatabaseClaimSpec{
			Provider:       infraApi.ProviderRef{Name: "rhai-db"},
			Database:       "analytics",
			DeletionPolicy: infraApi.DeletionPolicyRetain,
		},
		Status: infraApi.DatabaseClaimStatus{
			Provider: "rhai-db",
			Database: "analytics",
			Connection: infraApi.DatabaseConnectionStatus{
				Database: "analytics",
			},
		},
	}
	return claim, provider, secret
}

func ownerlessIssuanceSecret(claim *infraApi.DatabaseClaim) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.ClientCertificateName(claim.UID),
			Namespace: "odh-db-operator-system",
		},
		Data: map[string][]byte{
			postgres.SecretKeyTLSCert: []byte("cert"),
			postgres.SecretKeyTLSKey:  []byte("key"),
		},
	}
}

func ownedCredentialsSecret(t *testing.T, claim *infraApi.DatabaseClaim) *corev1.Secret {
	t.Helper()
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dbcontroller.SecretNameForDatabaseClaim(claim),
			Namespace: claim.Namespace,
		},
	}
	g := NewWithT(t)
	g.Expect(controllerutil.SetControllerReference(claim, secret, claimTestScheme(t))).To(Succeed())
	return secret
}

func fakeCleanupClient(t *testing.T, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(claimTestScheme(t)).WithObjects(objs...).Build()
}

// cleanupPG is a minimal postgres.Client fake for cleanupAction paths.
type cleanupPG struct {
	databases    map[string]bool
	roles        map[string]bool
	droppedRoles []string
	dropRoleErr  error
}

func (t *cleanupPG) Config() postgres.Config { return postgres.Config{} }
func (t *cleanupPG) Close()                  {}
func (t *cleanupPG) Ping(context.Context) error {
	return nil
}

func (t *cleanupPG) Exec(_ context.Context, query string, _ ...any) (pgconn.CommandTag, error) {
	if strings.Contains(query, "DROP ROLE") {
		if t.dropRoleErr != nil {
			return pgconn.CommandTag{}, t.dropRoleErr
		}
		start := strings.Index(query, `"`)
		end := strings.LastIndex(query, `"`)
		if start >= 0 && end > start {
			name := query[start+1 : end]
			delete(t.roles, name)
			t.droppedRoles = append(t.droppedRoles, name)
		}
	}
	return pgconn.CommandTag{}, nil
}

func (t *cleanupPG) Query(context.Context, string, ...any) (postgres.Rows, error) {
	return nil, fmt.Errorf("unexpected Query")
}

func (t *cleanupPG) QueryRow(_ context.Context, query string, args ...any) (pgx.Row, error) {
	if t.databases == nil {
		t.databases = map[string]bool{}
	}
	if t.roles == nil {
		t.roles = map[string]bool{}
	}
	name, _ := args[0].(string)
	switch {
	case strings.Contains(query, "pg_database"):
		return cleanupBoolRow{t.databases[name]}, nil
	case strings.Contains(query, "pg_roles"):
		return cleanupBoolRow{t.roles[name]}, nil
	default:
		return cleanupBoolRow{false}, nil
	}
}

type cleanupBoolRow struct{ v bool }

func (r cleanupBoolRow) Scan(dest ...any) error {
	ptr, ok := dest[0].(*bool)
	if !ok {
		return fmt.Errorf("expected *bool")
	}
	*ptr = r.v
	return nil
}
