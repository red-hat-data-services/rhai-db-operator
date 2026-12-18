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

package databaseprovider

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	. "github.com/onsi/gomega"
	fwapi "github.com/opendatahub-io/odh-platform-utilities/framework/api"
	odherrors "github.com/opendatahub-io/odh-platform-utilities/framework/controller/actions/errors"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	odhtypes "github.com/opendatahub-io/odh-platform-utilities/framework/controller/types"
	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	moduleconfig "github.com/opendatahub-io/opendatahub-db-operator/pkg/config"
	dbcontroller "github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	pginstance "github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres/instance"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
	secretvalue "github.com/opendatahub-io/opendatahub-db-operator/pkg/secret"
	configv1 "github.com/openshift/api/config/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
)

const internalStatefulSetKind = "StatefulSet"

func TestReconcileExternalActionReportsUnavailableSecret(t *testing.T) {
	g := NewWithT(t)
	provider := externalProvider()
	provider.Status.ServerVersion = "16.4"
	cli := testClient(t)
	rr := testRequest(t, cli, provider)

	err := (&Controller{}).reconcileExternalAction(context.Background(), rr)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(provider.Status.ServerVersion).To(BeEmpty())
	reachable := conditions.FindStatusCondition(provider, ConditionReachable)
	g.Expect(reachable).NotTo(BeNil())
	g.Expect(reachable.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(reachable.Reason).To(Equal("ConnectionSecretUnavailable"))
	g.Expect(reachable.Message).To(ContainSubstring("external-admin"))
	g.Expect(reachable.Message).To(ContainSubstring("Verify"))
	ready := conditions.FindStatusCondition(provider, string(fwapi.ConditionTypeReady))
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).NotTo(Equal(metav1.ConditionTrue))
	g.Expect(conditions.FindStatusCondition(provider, infraApi.ConditionOperationalLimitations)).To(BeNil())
}

func TestReconcileInternalActionReportsOperationalLimitationsBeforeSetup(t *testing.T) {
	g := NewWithT(t)
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "internal"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				TLS: &infraApi.InternalProviderTLSSpec{},
			},
		},
	}
	rr := testRequest(t, testClient(t), provider)
	m := &Controller{Options: Options{cfg: &moduleconfig.Config{}}}

	g.Expect(m.reconcileInternalAction(context.Background(), rr)).To(Succeed())
	limit := conditions.FindStatusCondition(provider, infraApi.ConditionOperationalLimitations)
	g.Expect(limit).NotTo(BeNil())
	g.Expect(limit.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(limit.Severity).To(Equal(fwapi.ConditionSeverityInfo))
	g.Expect(limit.Reason).To(Equal("SingleInstanceWithoutBackup"))
	g.Expect(limit.Message).To(Equal("The Internal provider is a single PostgreSQL instance without high availability or automated backup and restore. Use an appropriately managed External provider when those capabilities are required."))
	g.Expect(conditions.FindStatusCondition(provider, string(fwapi.ConditionTypeReady)).Status).NotTo(Equal(metav1.ConditionTrue))

	transition := limit.LastTransitionTime
	g.Expect(m.reconcileInternalAction(context.Background(), rr)).To(Succeed())
	g.Expect(conditions.FindStatusCondition(provider, infraApi.ConditionOperationalLimitations).LastTransitionTime).To(Equal(transition))
}

func TestInternalOperationalLimitationsDoNotBlockReadiness(t *testing.T) {
	g := NewWithT(t)
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "internal"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				Storage: infraApi.StorageSpec{Size: resource.MustParse("1Gi")},
			},
		},
	}
	rr := testRequest(t, testClient(t), provider)
	m := &Controller{Options: Options{cfg: &moduleconfig.Config{PostgresImage: moduleconfig.DefaultInternalPostgresImage}}}

	g.Expect(m.reconcileInternalAction(context.Background(), rr)).To(Succeed())
	g.Expect(conditions.FindStatusCondition(provider, infraApi.ConditionOperationalLimitations).Status).To(Equal(metav1.ConditionTrue))
	markReachable(rr, provider, metav1.ConditionTrue, conditions.WithReason(reasonInstanceRunning))
	g.Expect(conditions.FindStatusCondition(provider, string(fwapi.ConditionTypeReady)).Status).To(Equal(metav1.ConditionTrue))
}

func TestReconcileExternalActionReportsInvalidSecretWithoutReturningError(t *testing.T) {
	g := NewWithT(t)
	provider := externalProvider()
	provider.Status.ServerVersion = "16.4"
	secret := externalAdminSecret()
	secret.Data[postgres.SecretKeyPort] = []byte("not-a-port")
	cli := testClient(t, secret)
	rr := testRequest(t, cli, provider)

	g.Expect((&Controller{}).reconcileExternalAction(context.Background(), rr)).To(Succeed())
	g.Expect(provider.Status.ServerVersion).To(BeEmpty())
	reachable := conditions.FindStatusCondition(provider, ConditionReachable)
	g.Expect(reachable).NotTo(BeNil())
	g.Expect(reachable.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(reachable.Reason).To(Equal("ConnectionSecretInvalid"))
	g.Expect(reachable.Message).To(ContainSubstring("Correct the admin Secret"))
	g.Expect(reachable.Message).NotTo(ContainSubstring("secret"))
	tlsCondition := conditions.FindStatusCondition(provider, ConditionTLSConfiguration)
	g.Expect(tlsCondition).NotTo(BeNil())
	g.Expect(tlsCondition.Status).To(Equal(metav1.ConditionUnknown))
	ready := conditions.FindStatusCondition(provider, string(fwapi.ConditionTypeReady))
	g.Expect(ready).NotTo(BeNil())
	g.Expect(ready.Status).NotTo(Equal(metav1.ConditionTrue))
}

func TestReconcileExternalActionFollowsChangedTLSProfileWithoutCertManager(t *testing.T) {
	g := NewWithT(t)
	cli := testClient(t,
		externalAdminSecret(),
		&configv1.APIServer{
			ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
			Spec: configv1.APIServerSpec{TLSSecurityProfile: &configv1.TLSSecurityProfile{
				Type: configv1.TLSProfileIntermediateType,
			}},
		},
	)
	var minimumVersions []uint16
	var cipherSuites [][]uint16
	factory := func(_ context.Context, cfg postgres.Config) (postgres.Client, error) {
		tlsConfig := &tls.Config{}
		cfg.TLSConfigMutator(tlsConfig)
		minimumVersions = append(minimumVersions, tlsConfig.MinVersion)
		cipherSuites = append(cipherSuites, append([]uint16(nil), tlsConfig.CipherSuites...))
		return &fakePostgresClient{version: 160004}, nil
	}
	m := &Controller{Options: Options{PostgresClientFactory: factory}}
	provider := externalProvider()

	profiles := []*configv1.TLSSecurityProfile{
		{Type: configv1.TLSProfileIntermediateType},
		{
			Type: configv1.TLSProfileCustomType,
			Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
				MinTLSVersion: configv1.VersionTLS12,
				Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256"},
			}},
		},
	}
	for index, profile := range profiles {
		if index > 0 {
			apiServer := &configv1.APIServer{}
			g.Expect(cli.Get(context.Background(), client.ObjectKey{Name: "cluster"}, apiServer)).To(Succeed())
			apiServer.Spec.TLSSecurityProfile = profile
			g.Expect(cli.Update(context.Background(), apiServer)).To(Succeed())
		}
		rr := testRequest(t, cli, provider)
		g.Expect(m.reconcileExternalAction(context.Background(), rr)).To(Succeed())
	}

	g.Expect(minimumVersions).To(Equal([]uint16{tls.VersionTLS12, tls.VersionTLS12}))
	g.Expect(cipherSuites[0]).NotTo(Equal(cipherSuites[1]))
	g.Expect(cipherSuites[1]).To(Equal([]uint16{tls.TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256}))
	g.Expect(provider.Status.ServerVersion).To(Equal("16.4"))
	g.Expect(provider.Status.Connection).To(Equal(infraApi.ProviderConnectionStatus{
		Host:     "postgres.example.test",
		Port:     5432,
		Database: "postgres",
	}))
	g.Expect(provider.Status.TLS).To(Equal(&infraApi.ProviderTLSStatus{Enabled: true, Ready: true}))
	reachable := conditions.FindStatusCondition(provider, ConditionReachable)
	g.Expect(reachable.Status).To(Equal(metav1.ConditionTrue))
	version := conditions.FindStatusCondition(provider, ConditionServerVersion)
	g.Expect(version.Status).To(Equal(metav1.ConditionTrue))
	tlsCondition := conditions.FindStatusCondition(provider, ConditionTLSConfiguration)
	g.Expect(tlsCondition.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(tlsCondition.Reason).To(Equal(reasonTLSConfigured))
}

func TestReconcileExternalActionReportsUnsupportedTLSProfileCiphers(t *testing.T) {
	g := NewWithT(t)
	cli := fake.NewClientBuilder().
		WithScheme(testScheme(t)).
		WithObjects(
			externalAdminSecret(),
			&configv1.APIServer{
				ObjectMeta: metav1.ObjectMeta{Name: "cluster"},
				Spec: configv1.APIServerSpec{TLSSecurityProfile: &configv1.TLSSecurityProfile{
					Type: configv1.TLSProfileCustomType,
					Custom: &configv1.CustomTLSProfile{TLSProfileSpec: configv1.TLSProfileSpec{
						MinTLSVersion: configv1.VersionTLS12,
						Ciphers:       []string{"ECDHE-RSA-AES128-GCM-SHA256", "UNKNOWN-CIPHER-SENTINEL"},
					}},
				}},
			},
		).
		Build()
	m := &Controller{Options: Options{PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
		return &fakePostgresClient{version: 160004}, nil
	}}}
	provider := externalProvider()
	rr := testRequest(t, cli, provider)

	g.Expect(m.reconcileExternalAction(context.Background(), rr)).To(Succeed())
	tlsCondition := conditions.FindStatusCondition(provider, ConditionTLSConfiguration)
	g.Expect(tlsCondition).NotTo(BeNil())
	g.Expect(tlsCondition.Status).To(Equal(metav1.ConditionTrue))
	g.Expect(tlsCondition.Message).To(ContainSubstring("UNKNOWN-CIPHER-SENTINEL"))
}

func TestReconcileExternalActionReportsUnreachableWithoutReturningError(t *testing.T) {
	g := NewWithT(t)
	provider := externalProvider()
	provider.Status.ServerVersion = "15.8"
	cli := testClient(t, externalAdminSecret())
	clientCalls := 0
	m := &Controller{Options: Options{PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
		clientCalls++
		return &fakePostgresClient{pingErr: errors.New("network unreachable")}, nil
	}}}
	rr := testRequest(t, cli, provider)

	g.Expect(m.reconcileExternalAction(context.Background(), rr)).To(Succeed())
	g.Expect(clientCalls).To(Equal(1))
	g.Expect(provider.Status.ServerVersion).To(BeEmpty())
	reachable := conditions.FindStatusCondition(provider, ConditionReachable)
	g.Expect(reachable.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(reachable.Message).To(ContainSubstring("network unreachable"))
	g.Expect(reachable.Message).To(ContainSubstring("Verify"))
	version := conditions.FindStatusCondition(provider, ConditionServerVersion)
	g.Expect(version.Status).To(Equal(metav1.ConditionUnknown))
	ready := conditions.FindStatusCondition(provider, string(fwapi.ConditionTypeReady))
	g.Expect(ready.Status).NotTo(Equal(metav1.ConditionTrue))
}

// TestReconcileExternalActionConnectionRefusedRequeuesQuickly covers the retry
// classification this path acts on: a refused connection must still requeue
// quickly once the driver error is projected at the client boundary.
func TestReconcileExternalActionConnectionRefusedRequeuesQuickly(t *testing.T) {
	g := NewWithT(t)

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	g.Expect(err).NotTo(HaveOccurred())

	port := listener.Addr().(*net.TCPAddr).Port
	g.Expect(listener.Close()).To(Succeed())

	secret := externalAdminSecret()
	secret.Data[postgres.SecretKeyHost] = []byte("127.0.0.1")
	secret.Data[postgres.SecretKeyPort] = []byte(strconv.Itoa(port))
	secret.Data[postgres.SecretKeySSLMode] = []byte(postgres.SSLModeDisable)

	provider := externalProvider()
	rr := testRequest(t, testClient(t, secret), provider)
	m := &Controller{}

	err = m.reconcileExternalAction(context.Background(), rr)

	var stop odherrors.StopError
	g.Expect(errors.As(err, &stop)).To(BeTrue(), "a refused connection requeues instead of failing reconciliation")
	g.Expect(stop.RequeueAfter()).To(Equal(time.Second))

	reachable := conditions.FindStatusCondition(provider, ConditionReachable)
	g.Expect(reachable.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(reachable.Message).To(ContainSubstring("connection refused"))
	g.Expect(reachable.Message).NotTo(ContainSubstring(string(secret.Data[postgres.SecretKeyPassword])))
}

func TestReconcileExternalActionRedactsPasswordFromConnectionFailure(t *testing.T) {
	g := NewWithT(t)
	secret := externalAdminSecret()
	cli := testClient(t, secret)
	provider := externalProvider()
	m := &Controller{Options: Options{PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
		return &fakePostgresClient{pingErr: postgres.ProjectError(
			"ping",
			errors.New("authentication failed for password secret"),
			secretvalue.FromBytes(secret.Data[postgres.SecretKeyPassword]),
		)}, nil
	}}}
	rr := testRequest(t, cli, provider)

	g.Expect(m.reconcileExternalAction(context.Background(), rr)).To(Succeed())
	reachable := conditions.FindStatusCondition(provider, ConditionReachable)
	g.Expect(reachable).NotTo(BeNil())
	g.Expect(reachable.Message).To(ContainSubstring("[REDACTED]"))
	g.Expect(reachable.Message).NotTo(ContainSubstring(string(secret.Data[postgres.SecretKeyPassword])))
}

func TestReconcileExternalActionKeepsOutOfRangeServerUsable(t *testing.T) {
	g := NewWithT(t)
	secret := externalAdminSecret()
	secret.Data[postgres.SecretKeySSLMode] = []byte(postgres.SSLModeDisable)
	cli := testClient(t, secret)
	provider := externalProvider()
	m := &Controller{Options: Options{PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
		return &fakePostgresClient{version: 180000}, nil
	}}}
	rr := testRequest(t, cli, provider)

	g.Expect(m.reconcileExternalAction(context.Background(), rr)).To(Succeed())
	g.Expect(provider.Status.ServerVersion).To(Equal("18.0"))
	reachable := conditions.FindStatusCondition(provider, ConditionReachable)
	g.Expect(reachable.Status).To(Equal(metav1.ConditionTrue))
	version := conditions.FindStatusCondition(provider, ConditionServerVersion)
	g.Expect(version.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(version.Message).To(ContainSubstring("outside the tested range"))
	ready := conditions.FindStatusCondition(provider, string(fwapi.ConditionTypeReady))
	g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
}

func TestReconcileInternalActionNetworkPolicyAllowsOperatorAndProvisionedClaimNamespaces(t *testing.T) {
	g := NewWithT(t)
	provider := &infraApi.DatabaseProvider{ObjectMeta: metav1.ObjectMeta{Name: "internal"}, Spec: infraApi.DatabaseProviderSpec{
		Type: infraApi.ProviderTypeInternal,
		Internal: &infraApi.InternalProviderSpec{
			Namespace: "database-system", Storage: infraApi.StorageSpec{Size: resource.MustParse("1Gi")},
		},
	}}
	activeSchema := &infraApi.SchemaClaim{ObjectMeta: metav1.ObjectMeta{Name: "schema-active", Namespace: "workload-z"}, Spec: infraApi.SchemaClaimSpec{Provider: infraApi.ProviderRef{Name: "internal"}}}
	activeSchema.Status.Conditions = []fwapi.Condition{{Type: dbcontroller.ConditionProvisioned, Status: metav1.ConditionTrue}}
	activeDatabase := &infraApi.DatabaseClaim{ObjectMeta: metav1.ObjectMeta{Name: "database-active", Namespace: "workload-a"}, Status: infraApi.DatabaseClaimStatus{Provider: "internal"}}
	activeDatabase.Status.Conditions = []fwapi.Condition{{Type: dbcontroller.ConditionProvisioned, Status: metav1.ConditionTrue}}
	duplicateNamespace := &infraApi.DatabaseClaim{ObjectMeta: metav1.ObjectMeta{Name: "database-duplicate", Namespace: "workload-z"}, Spec: infraApi.DatabaseClaimSpec{Provider: infraApi.ProviderRef{Name: "internal"}}}
	duplicateNamespace.Status.Conditions = []fwapi.Condition{{Type: dbcontroller.ConditionProvisioned, Status: metav1.ConditionTrue}}
	unprovisioned := &infraApi.SchemaClaim{ObjectMeta: metav1.ObjectMeta{Name: "schema-pending", Namespace: "workload-pending"}, Spec: infraApi.SchemaClaimSpec{Provider: infraApi.ProviderRef{Name: "internal"}}}
	otherProvider := &infraApi.DatabaseClaim{ObjectMeta: metav1.ObjectMeta{Name: "database-other", Namespace: "workload-other"}, Spec: infraApi.DatabaseClaimSpec{Provider: infraApi.ProviderRef{Name: "another-provider"}}}
	otherProvider.Status.Conditions = []fwapi.Condition{{Type: dbcontroller.ConditionProvisioned, Status: metav1.ConditionTrue}}
	rr := testRequest(t, testClient(t, activeSchema, activeDatabase, duplicateNamespace, unprovisioned, otherProvider), provider)
	m := &Controller{Options: Options{cfg: &moduleconfig.Config{
		OperatorNamespace: "operator-system",
		PostgresImage:     moduleconfig.DefaultInternalPostgresImage,
	}}}

	g.Expect(m.reconcileInternalAction(context.Background(), rr)).To(Succeed())
	var policy *unstructured.Unstructured
	for i := range rr.Resources {
		if rr.Resources[i].GetKind() == "NetworkPolicy" {
			policy = &rr.Resources[i]
			break
		}
	}
	g.Expect(policy).NotTo(BeNil())
	if policy == nil {
		return
	}
	rendered := &networkingv1.NetworkPolicy{}
	g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(policy.Object, rendered)).To(Succeed())
	g.Expect(rendered.Spec.Ingress).To(HaveLen(1))
	g.Expect(rendered.Spec.Ingress[0].From).To(ConsistOf(
		networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"kubernetes.io/metadata.name": "operator-system"}}, PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": "opendatahub-db-operator"}}},
		networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "kubernetes.io/metadata.name", Operator: metav1.LabelSelectorOpIn, Values: []string{"workload-a", "workload-z"}}}}},
	))
}

func TestReconcileInternalActionDefaultsPostgresResources(t *testing.T) {
	tests := []struct {
		name     string
		provided corev1.ResourceRequirements
		expected corev1.ResourceRequirements
	}{
		{name: "no provider resources", expected: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("4Gi")}, Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("1Gi")}}},
		{name: "partial provider resources override defaults", provided: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("6Gi")}, Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("750m")}}, expected: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("6Gi")}, Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("750m"), corev1.ResourceMemory: resource.MustParse("1Gi")}}},
		{name: "explicit request above default limit", provided: corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3")}}, expected: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3"), corev1.ResourceMemory: resource.MustParse("4Gi")}, Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("3"), corev1.ResourceMemory: resource.MustParse("1Gi")}}},
		{name: "explicit limit below default request", provided: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("512Mi")}}, expected: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("2"), corev1.ResourceMemory: resource.MustParse("512Mi")}, Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("512Mi")}}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			provider := &infraApi.DatabaseProvider{ObjectMeta: metav1.ObjectMeta{Name: "internal"}, Spec: infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal, Internal: &infraApi.InternalProviderSpec{Namespace: "database-system", Storage: infraApi.StorageSpec{Size: resource.MustParse("1Gi")}, Resources: *tc.provided.DeepCopy()}}}
			rr := testRequest(t, testClient(t), provider)
			m := &Controller{Options: Options{cfg: &moduleconfig.Config{
				PostgresImage: moduleconfig.DefaultInternalPostgresImage,
			}}}
			g.Expect(m.reconcileInternalAction(context.Background(), rr)).To(Succeed())
			var container *corev1.Container
			for i := range rr.Resources {
				if rr.Resources[i].GetKind() == internalStatefulSetKind {
					statefulSet := &appsv1.StatefulSet{}
					g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(rr.Resources[i].Object, statefulSet)).To(Succeed())
					g.Expect(statefulSet.Spec.Replicas).NotTo(BeNil())
					g.Expect(*statefulSet.Spec.Replicas).To(Equal(pginstance.InternalPostgresReplicaCount))
					container = &statefulSet.Spec.Template.Spec.Containers[0]
				}
			}
			g.Expect(container).NotTo(BeNil())
			if container != nil {
				g.Expect(container.Resources).To(Equal(tc.expected))
			}
		})
	}
}

func TestReconcileInternalActionUsesConfiguredPostgresImage(t *testing.T) {
	const postgresImage = "registry.redhat.io/rhel9/postgresql-16"

	for _, extension := range []string{"vector", "pg_trgm", "uuid-ossp", "pgcrypto"} {
		t.Run(extension, func(t *testing.T) {
			g := NewWithT(t)
			provider := &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "internal"},
				Spec: infraApi.DatabaseProviderSpec{
					Type: infraApi.ProviderTypeInternal,
					Internal: &infraApi.InternalProviderSpec{
						Namespace:  "database-system",
						Storage:    infraApi.StorageSpec{Size: resource.MustParse("1Gi")},
						Extensions: []string{extension},
					},
				},
			}
			rr := testRequest(t, testClient(t), provider)
			m := &Controller{Options: Options{cfg: &moduleconfig.Config{
				PostgresImage: postgresImage,
			}}}

			g.Expect(m.reconcileInternalAction(context.Background(), rr)).To(Succeed())

			for i := range rr.Resources {
				if rr.Resources[i].GetKind() != internalStatefulSetKind {
					continue
				}
				statefulSet := &appsv1.StatefulSet{}
				g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(rr.Resources[i].Object, statefulSet)).To(Succeed())
				g.Expect(statefulSet.Spec.Template.Spec.Containers).To(HaveLen(1))
				g.Expect(statefulSet.Spec.Template.Spec.Containers[0].Image).To(Equal(postgresImage))
				return
			}

			t.Fatal("internal provider did not render a StatefulSet")
		})
	}
}

func TestInternalReadinessRequiresDesiredReplicaCount(t *testing.T) {
	for _, tc := range []struct {
		name          string
		readyReplicas int32
		ready         bool
		serverVersion int
		wantVersion   string
		clientAuth    bool
	}{
		{name: "not ready", readyReplicas: 0},
		{name: "current server ready", readyReplicas: pginstance.InternalPostgresReplicaCount, ready: true,
			serverVersion: 160013, wantVersion: "16.13"},
		{
			name: "older server stays ready for passwords", readyReplicas: pginstance.InternalPostgresReplicaCount,
			ready: true, serverVersion: 150017, wantVersion: "15.17", clientAuth: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			provider := &infraApi.DatabaseProvider{ObjectMeta: metav1.ObjectMeta{Name: "internal"}, Spec: infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal, Internal: &infraApi.InternalProviderSpec{Namespace: "database-system"}}}
			if tc.clientAuth {
				provider.Spec.Internal.TLS = &infraApi.InternalProviderTLSSpec{}
				provider.Spec.Internal.ClientAuth = &infraApi.InternalProviderClientAuthSpec{}
			}
			sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "internal", Namespace: "database-system"}, Status: appsv1.StatefulSetStatus{ReadyReplicas: tc.readyReplicas}}
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "internal-admin", Namespace: "database-system"}, Data: map[string][]byte{postgres.SecretKeyHost: []byte("internal.database-system.svc"), postgres.SecretKeyPort: []byte("5432"), postgres.SecretKeyUser: []byte("postgres"), postgres.SecretKeyPassword: []byte("original-password"), postgres.SecretKeyDatabase: []byte("postgres")}}
			m := &Controller{Options: Options{
				cfg: &moduleconfig.Config{},
				PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) {
					return &fakePostgresClient{version: tc.serverVersion}, nil
				},
			}}
			rr := testRequest(t, testClient(t, sts, secret), provider)
			rr.Conditions.Mark(ConditionTLSConfiguration, metav1.ConditionTrue)
			g.Expect(m.internalReadinessAction(context.Background(), rr)).To(Succeed())
			reachable := conditions.FindStatusCondition(provider, ConditionReachable)
			if tc.ready {
				g.Expect(reachable.Status).To(Equal(metav1.ConditionTrue))
			} else {
				g.Expect(reachable.Status).To(Equal(metav1.ConditionFalse))
			}
			g.Expect(provider.Status.ServerVersion).To(Equal(tc.wantVersion))
			if tc.clientAuth {
				g.Expect(m.internalClientAuthReadinessAction(t.Context(), rr)).To(Succeed())
				login := conditions.FindStatusCondition(provider, dbcontroller.ConditionClientAuthReady)
				g.Expect(login).NotTo(BeNil())
				g.Expect(login.Status).To(Equal(metav1.ConditionFalse))
				g.Expect(login.Reason).To(Equal(dbcontroller.ReasonClientCertificatePostgresVersionUnsupported))
			}
		})
	}
}

func TestInternalClientCAKeepsSigningKeyAndDetectsLoss(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	provider := &infraApi.DatabaseProvider{ObjectMeta: metav1.ObjectMeta{Name: "internal", UID: "provider-uid"}}
	cli := testClient(t)
	key := client.ObjectKey{Namespace: "operator-system", Name: "internal-client-ca-key"}

	ca, err := ensureInternalClientCA(ctx, cli, key, provider, false)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(metav1.IsControlledBy(ca, provider)).To(BeTrue())
	_, err = validateInternalClientCA(ca, time.Now())
	g.Expect(err).NotTo(HaveOccurred())
	current, err := ensureInternalClientCA(ctx, cli, key, provider, true)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(current.ResourceVersion).To(Equal(ca.ResourceVersion))

	g.Expect(cli.Delete(ctx, current)).To(Succeed())
	_, err = ensureInternalClientCA(ctx, cli, key, provider, true)
	g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "an established issuer must not get a replacement signing key")
}

func TestReconcileInternalClientAuthRendersOwnedIssuerAndPublicTrust(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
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
	cfg := &moduleconfig.Config{OperatorNamespace: "operator-system"}
	issuerKey := client.ObjectKey{Namespace: cfg.OperatorNamespace, Name: "internal-client-ca"}
	secretKey := client.ObjectKey{Namespace: issuerKey.Namespace, Name: issuerKey.Name + "-key"}
	issuer := desiredClientCAIssuer(issuerKey, secretKey.Name)
	ready := []any{map[string]any{"type": "Ready", "status": "True"}}
	g.Expect(unstructured.SetNestedSlice(issuer.Object, ready, "status", "conditions")).To(Succeed())
	cli := testClient(t, issuer)
	ca, err := ensureInternalClientCA(ctx, cli, secretKey, provider, false)
	g.Expect(err).NotTo(HaveOccurred())
	publicCA := string(ca.Data[corev1.TLSCertKey])
	ca.Data[corev1.TLSCertKey] = append(ca.Data[corev1.TLSCertKey], ca.Data[corev1.TLSPrivateKeyKey]...)
	g.Expect(cli.Update(ctx, ca)).To(Succeed())

	controller := NewController(cfg)
	rr := testRequest(t, cli, provider)
	_, err = controller.reconcileInternalClientAuth(ctx, rr, provider)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(rr.Resources).To(HaveLen(2))
	desired := &rr.Resources[0]
	g.Expect(desired.GroupVersionKind()).To(Equal(gvk.CertManagerIssuer))
	g.Expect(client.ObjectKeyFromObject(desired)).To(Equal(issuerKey))
	g.Expect(metav1.IsControlledBy(desired, provider)).To(BeTrue())
	trust := &rr.Resources[1]
	g.Expect(trust.GetKind()).To(Equal("ConfigMap"))
	publishedCA, _, err := unstructured.NestedString(trust.Object, "data", postgres.SecretKeyCA)
	g.Expect(err).NotTo(HaveOccurred())
	if publishedCA != publicCA {
		t.Fatal("the trust ConfigMap must contain only the CA certificate")
	}

	g.Expect(cli.Get(ctx, issuerKey, issuer)).To(Succeed())
	issuer.SetOwnerReferences(desired.GetOwnerReferences())
	g.Expect(cli.Update(ctx, issuer)).To(Succeed())
	state, err := controller.reconcileInternalClientAuth(ctx, testRequest(t, cli, provider), provider)
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(state.blocker).To(BeEmpty())
}

func TestAddInternalResourcesRendersStatefulSetWhenClientCAIsUnavailable(t *testing.T) {
	const missingSignerMessage = "Restore the Internal client CA signing Secret"
	for _, tc := range []struct {
		name           string
		appliedTrust   bool
		caYearOffset   int
		invalidCA      bool
		blocker        string
		wantLoginReady bool
	}{
		{name: "signing Secret and Issuer lost", appliedTrust: true, blocker: missingSignerMessage, wantLoginReady: true},
		{name: "invalid signing Secret", appliedTrust: true, invalidCA: true, blocker: "matching private key", wantLoginReady: true},
		{name: "expired applied trust", appliedTrust: true, caYearOffset: -11, blocker: missingSignerMessage},
		{name: "no public trust remains", blocker: missingSignerMessage},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			provider := &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "internal", UID: "recovering-provider-uid"},
				Spec: infraApi.DatabaseProviderSpec{
					Type: infraApi.ProviderTypeInternal,
					Internal: &infraApi.InternalProviderSpec{
						Namespace:  "database-system",
						TLS:        &infraApi.InternalProviderTLSSpec{},
						ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
					},
				},
			}
			cfg := &moduleconfig.Config{OperatorNamespace: "operator-system"}
			issuerKey := client.ObjectKey{Namespace: cfg.OperatorNamespace, Name: "internal-client-ca"}
			secretKey := client.ObjectKey{Namespace: issuerKey.Namespace, Name: issuerKey.Name + "-key"}
			ca, err := newInternalClientCA(secretKey, time.Now().AddDate(tc.caYearOffset, 0, 0))
			g.Expect(err).NotTo(HaveOccurred())
			const trustName = "internal-client-auth"
			cli := testClient(t)
			var trust pginstance.ClientAuth
			if tc.appliedTrust {
				var applied *corev1.ConfigMap
				applied, trust = pginstance.ClientAuthConfig(provider.Spec.Internal.Namespace, trustName, ca.Data[corev1.TLSCertKey])
				g.Expect(controllerutil.SetControllerReference(provider, applied, cli.Scheme())).To(Succeed())
				g.Expect(cli.Create(ctx, applied)).To(Succeed())
			} else {
				g.Expect(cli.Create(ctx, desiredClientCAIssuer(issuerKey, secretKey.Name))).To(Succeed())
			}
			if tc.invalidCA {
				ca.Data[corev1.TLSPrivateKeyKey] = []byte("invalid key")
				g.Expect(controllerutil.SetControllerReference(provider, ca, cli.Scheme())).To(Succeed())
				g.Expect(cli.Create(ctx, ca)).To(Succeed())
			}

			controller := NewController(cfg)
			rr := testRequest(t, cli, provider)
			g.Expect(controller.addInternalResources(ctx, rr, provider, TLSState{
				Enabled: true, Ready: true, TLSSecretHash: "renewed-server-tls",
			}, false)).To(Succeed())
			sts := &appsv1.StatefulSet{}
			for _, resource := range rr.Resources {
				g.Expect(resource.GetName()).NotTo(Equal(trustName), "preserve the applied ConfigMap contents while issuance is blocked")
				if resource.GetKind() == internalStatefulSetKind {
					g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(resource.Object, sts)).To(Succeed())
				}
			}
			g.Expect(sts.Name).To(Equal(provider.Name))
			g.Expect(sts.Spec.Template.Annotations).To(HaveKeyWithValue("db.infrastructure.opendatahub.io/tls-secret-hash", "renewed-server-tls"))
			g.Expect(sts.Spec.Template.Annotations[pginstance.ClientAuthConfigHashAnnotation]).To(Equal(trust.ConfigHash))
			g.Expect(sts.Spec.Template.Spec.Volumes).To(ContainElement(HaveField("PersistentVolumeClaim.ClaimName", provider.Name)))
			if tc.appliedTrust {
				sts.Generation = 1
				sts.Status = appsv1.StatefulSetStatus{
					ObservedGeneration: 1, CurrentRevision: "ready", UpdateRevision: "ready", ReadyReplicas: 1, UpdatedReplicas: 1,
				}
				g.Expect(cli.Create(ctx, sts)).To(Succeed())
				rr.Conditions.MarkTrue(ConditionReachable)
				rr.Extensions[internalServerVersionKey] = internalServerVersionCheck{version: postgres.Version{Major: 16}}
			}
			g.Expect(controller.internalClientAuthReadinessAction(ctx, rr)).To(Succeed())
			issuance := conditions.FindStatusCondition(provider, dbcontroller.ConditionClientCertificateIssuanceReady)
			g.Expect(issuance).NotTo(BeNil())
			g.Expect(issuance.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(issuance.Message).To(ContainSubstring(tc.blocker))
			g.Expect(conditions.IsStatusConditionTrue(provider, dbcontroller.ConditionClientAuthReady)).To(Equal(tc.wantLoginReady))
		})
	}
}

func TestInternalClientCARevisionWhenRebuildingTrust(t *testing.T) {
	for _, tc := range []struct {
		name           string
		corruptedTrust bool
	}{
		{name: "missing trust ConfigMap"},
		{name: "invalid trust with a stale revision", corruptedTrust: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			ctx := t.Context()
			provider := &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "internal", UID: "rotating-provider"},
				Spec: infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal, Internal: &infraApi.InternalProviderSpec{
					TLS: &infraApi.InternalProviderTLSSpec{}, ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
				}},
			}
			cfg := &moduleconfig.Config{OperatorNamespace: "operator-system"}
			issuerKey := client.ObjectKey{Namespace: cfg.OperatorNamespace, Name: dbcontroller.InternalClientCAIssuerName(provider.Name)}
			signingKey := client.ObjectKey{Namespace: issuerKey.Namespace, Name: issuerKey.Name + "-key"}
			issuer := desiredClientCAIssuer(issuerKey, signingKey.Name)
			cli := testClient(t, issuer)
			ca, err := ensureInternalClientCA(ctx, cli, signingKey, provider, false)
			g.Expect(err).NotTo(HaveOccurred())
			if tc.corruptedTrust {
				trust, _ := pginstance.ClientAuthConfig(cfg.OperatorNamespace, dbcontroller.InternalClientAuthConfigMapName(provider.Name), []byte("malformed"))
				trust.Annotations = map[string]string{dbcontroller.InternalClientCARevisionAnnotation: "previous"}
				g.Expect(controllerutil.SetControllerReference(provider, trust, cli.Scheme())).To(Succeed())
				g.Expect(cli.Create(ctx, trust)).To(Succeed())
			}

			rr := testRequest(t, cli, provider)
			_, err = NewController(cfg).reconcileInternalClientAuth(ctx, rr, provider)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(rr.Resources).To(HaveLen(2))
			trust := rr.Resources[1]
			block, _ := pem.Decode(ca.Data[postgres.SecretKeyTLSCert])
			g.Expect(block).NotTo(BeNil())
			g.Expect(trust.GetAnnotations()).To(HaveKeyWithValue(dbcontroller.InternalClientCARevisionAnnotation,
				fmt.Sprintf("%x", sha256.Sum256(block.Bytes))))
		})
	}
}

func TestInternalClientCARotationWaitsForPublishedCredentials(t *testing.T) {
	g := NewWithT(t)
	ctx := t.Context()
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "internal", UID: "rotating-provider"},
		Spec: infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal, Internal: &infraApi.InternalProviderSpec{
			TLS: &infraApi.InternalProviderTLSSpec{}, ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
		}},
	}
	claim := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Namespace: "consumer", Name: "analytics", UID: "rotating-claim"},
		Spec:       infraApi.DatabaseClaimSpec{Auth: &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate}},
		Status:     infraApi.DatabaseClaimStatus{Provider: provider.Name},
	}
	cfg := &moduleconfig.Config{OperatorNamespace: "operator-system"}
	issuerKey := client.ObjectKey{Namespace: cfg.OperatorNamespace, Name: dbcontroller.InternalClientCAIssuerName(provider.Name)}
	secretKey := client.ObjectKey{Namespace: issuerKey.Namespace, Name: issuerKey.Name + "-key"}
	oldCA, err := newInternalClientCA(secretKey, time.Now().AddDate(-11, 0, 0))
	g.Expect(err).NotTo(HaveOccurred())
	replacement, err := newInternalClientCA(secretKey, time.Now())
	g.Expect(err).NotTo(HaveOccurred())
	configName := dbcontroller.InternalClientAuthConfigMapName(provider.Name)
	trust, _ := pginstance.ClientAuthConfig(issuerKey.Namespace, configName, oldCA.Data[corev1.TLSCertKey])
	cli := testClient(t, claim)
	for _, obj := range []client.Object{replacement, trust} {
		g.Expect(controllerutil.SetControllerReference(provider, obj, cli.Scheme())).To(Succeed())
		g.Expect(cli.Create(ctx, obj)).To(Succeed())
	}
	credentials := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Namespace: claim.Namespace, Name: dbcontroller.SecretNameForDatabaseClaim(claim),
	}}
	g.Expect(controllerutil.SetControllerReference(claim, credentials, cli.Scheme())).To(Succeed())
	writeRotationTestPair(t, credentials, claim, oldCA, "")
	g.Expect(cli.Create(ctx, credentials)).To(Succeed())

	m := NewController(cfg)
	reconcile := func() *corev1.ConfigMap {
		rr := testRequest(t, cli, provider)
		_, err := m.reconcileInternalClientAuth(ctx, rr, provider)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(rr.Resources).To(HaveLen(2))
		desired := &corev1.ConfigMap{}
		g.Expect(runtime.DefaultUnstructuredConverter.FromUnstructured(rr.Resources[1].Object, desired)).To(Succeed())
		return desired
	}
	staged := reconcile()
	stagedPEM := string(replacement.Data[corev1.TLSCertKey]) + string(oldCA.Data[corev1.TLSCertKey])
	revision := staged.Annotations[dbcontroller.InternalClientCARevisionAnnotation]
	g.Expect(revision).NotTo(BeEmpty())
	g.Expect(staged.Data[postgres.SecretKeyCA]).To(Equal(stagedPEM))
	trust.Data, trust.Annotations = staged.Data, staged.Annotations
	g.Expect(cli.Update(ctx, trust)).To(Succeed())
	g.Expect(reconcile().Data[postgres.SecretKeyCA]).To(Equal(stagedPEM))

	writeRotationTestPair(t, credentials, claim, replacement, "")
	g.Expect(cli.Update(ctx, credentials)).To(Succeed())
	g.Expect(reconcile().Data[postgres.SecretKeyCA]).To(Equal(stagedPEM), "require proof that the replacement Certificate was issued")

	writeRotationTestPair(t, credentials, claim, replacement, revision)
	g.Expect(cli.Update(ctx, credentials)).To(Succeed())
	retired := reconcile()
	g.Expect(retired.Data[postgres.SecretKeyCA]).To(Equal(string(replacement.Data[corev1.TLSCertKey])))
	g.Expect(retired.Annotations).To(HaveKeyWithValue(dbcontroller.InternalClientCARevisionAnnotation, revision))
}

func writeRotationTestPair(t *testing.T, secret *corev1.Secret, claim *infraApi.DatabaseClaim, ca *corev1.Secret, revision string) {
	t.Helper()
	g := NewWithT(t)
	signer, err := tls.X509KeyPair(ca.Data[corev1.TLSCertKey], ca.Data[corev1.TLSPrivateKeyKey])
	g.Expect(err).NotTo(HaveOccurred())
	root, err := x509.ParseCertificate(signer.Certificate[0])
	g.Expect(err).NotTo(HaveOccurred())
	role := dbcontroller.RoleNameForDatabaseClaim(claim)
	now := time.Now()
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: role},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	if revision != "" {
		uri, err := url.Parse("urn:opendatahub:client-ca:" + revision)
		g.Expect(err).NotTo(HaveOccurred())
		leaf.URIs = []*url.URL{uri}
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	g.Expect(err).NotTo(HaveOccurred())
	der, err := x509.CreateCertificate(rand.Reader, leaf, root, &leafKey.PublicKey, signer.PrivateKey)
	g.Expect(err).NotTo(HaveOccurred())
	cert := pem.EncodeToMemory(&pem.Block{Type: certPEMBlockType, Bytes: der})
	keyDER, err := x509.MarshalPKCS8PrivateKey(leafKey)
	g.Expect(err).NotTo(HaveOccurred())
	key := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})
	cfg := postgres.Config{Host: "postgres.example.test", Port: postgres.DefaultPort, SSLRootCert: string(ca.Data[corev1.TLSCertKey])}
	g.Expect(dbcontroller.ApplyClientCertificateCredentials(secret, cfg, role, cert, key, "analytics", claim.UID)).To(Succeed())
}

func TestClientAuthRolloutReadiness(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func(*appsv1.StatefulSet)
		ready  bool
	}{
		{name: "current ready replica", mutate: func(_ *appsv1.StatefulSet) {}, ready: true},
		{name: "old template", mutate: func(sts *appsv1.StatefulSet) { sts.Spec.Template.Annotations = nil }},
		{name: "old generation", mutate: func(sts *appsv1.StatefulSet) { sts.Status.ObservedGeneration-- }},
		{name: "old replica", mutate: func(sts *appsv1.StatefulSet) { sts.Status.CurrentRevision = "old" }},
		{name: "starting replica", mutate: func(sts *appsv1.StatefulSet) { sts.Status.ReadyReplicas = 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Generation: 2},
				Spec: appsv1.StatefulSetSpec{Template: corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{pginstance.ClientAuthConfigHashAnnotation: "new-config"}},
				}},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: 2,
					ReadyReplicas:      1,
					UpdatedReplicas:    1,
					CurrentRevision:    "new",
					UpdateRevision:     "new",
				},
			}
			tc.mutate(sts)
			NewWithT(t).Expect(pginstance.ClientAuthRolloutReady(sts, "new-config")).To(Equal(tc.ready))
		})
	}
}

func TestMarkInternalTLSConfigurationPrefersDisabledState(t *testing.T) {
	g := NewWithT(t)
	provider := &infraApi.DatabaseProvider{}
	rr := testRequest(t, testClient(t), provider)

	markInternalTLSConfiguration(rr, TLSState{}, errors.New("admin Secret unavailable"))

	condition := conditions.FindStatusCondition(provider, ConditionTLSConfiguration)
	g.Expect(condition).NotTo(BeNil())
	g.Expect(condition.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(condition.Reason).To(Equal(reasonTLSNotEnabled))
}

func TestResolveInternalTLSStateRequiresCompleteCredentials(t *testing.T) {
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "internal"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				Namespace: "database-system",
				TLS:       &infraApi.InternalProviderTLSSpec{},
			},
		},
	}
	cfg := &moduleconfig.Config{OperatorNamespace: "operator-system"}

	for _, tc := range []struct {
		name  string
		data  map[string][]byte
		ready bool
	}{
		{
			name: "CA only",
			data: map[string][]byte{postgres.SecretKeyCA: []byte("ca")},
		},
		{
			name: "CA and certificate without key",
			data: map[string][]byte{
				postgres.SecretKeyCA: []byte("ca"),
				"tls.crt":            []byte("certificate"),
			},
		},
		{
			name: "complete credentials",
			data: map[string][]byte{
				postgres.SecretKeyCA: []byte("ca"),
				"tls.crt":            []byte("certificate"),
				"tls.key":            []byte("key"),
			},
			ready: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      internalTLSSecretName(provider),
					Namespace: "database-system",
				},
				Data: tc.data,
			}

			state, err := resolveInternalTLSState(context.Background(), testClient(t, secret), provider, cfg)

			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(state.Ready).To(Equal(tc.ready))
		})
	}
}

func TestAddInternalResourcesDefersStatefulSetUntilTLSIsReady(t *testing.T) {
	g := NewWithT(t)
	provider := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "internal"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeInternal,
			Internal: &infraApi.InternalProviderSpec{
				Namespace: "database-system",
				Storage:   infraApi.StorageSpec{Size: resource.MustParse("1Gi")},
				TLS:       &infraApi.InternalProviderTLSSpec{},
			},
		},
	}
	rr := testRequest(t, testClient(t), provider)
	m := &Controller{Options: Options{cfg: &moduleconfig.Config{
		OperatorNamespace: "operator-system",
		PostgresImage:     moduleconfig.DefaultInternalPostgresImage,
	}}}

	g.Expect(m.addInternalResources(context.Background(), rr, provider, TLSState{Enabled: true}, false)).To(Succeed())

	kinds := make(map[string]struct{}, len(rr.Resources))
	for i := range rr.Resources {
		kinds[rr.Resources[i].GetKind()] = struct{}{}
	}
	g.Expect(kinds).NotTo(HaveKey(internalStatefulSetKind))
	g.Expect(kinds).To(HaveKey("Certificate"))
	g.Expect(kinds).To(HaveKey("Issuer"))
	g.Expect(kinds).To(HaveKey("ConfigMap"))
}

func TestInternalReadinessRejectsUnusableAdminSecret(t *testing.T) {
	g := NewWithT(t)
	provider := &infraApi.DatabaseProvider{ObjectMeta: metav1.ObjectMeta{Name: "internal"}, Spec: infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal, Internal: &infraApi.InternalProviderSpec{Namespace: "database-system"}}}
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "internal", Namespace: "database-system"}, Status: appsv1.StatefulSetStatus{ReadyReplicas: pginstance.InternalPostgresReplicaCount}}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "internal-admin", Namespace: "database-system"}, Data: map[string][]byte{postgres.SecretKeyHost: []byte("internal.database-system.svc"), postgres.SecretKeyPort: []byte("5432"), postgres.SecretKeyUser: []byte("postgres"), postgres.SecretKeyPassword: []byte("new-password"), postgres.SecretKeyDatabase: []byte("postgres")}}
	m := &Controller{Options: Options{cfg: &moduleconfig.Config{}, PostgresClientFactory: func(_ context.Context, cfg postgres.Config) (postgres.Client, error) {
		return &fakePostgresClient{pingErr: postgres.ProjectError(
			"ping",
			errors.New("authentication failed for new-password"),
			cfg.Password,
		)}, nil
	}}}
	rr := testRequest(t, testClient(t, sts, secret), provider)
	rr.Conditions.Mark(ConditionTLSConfiguration, metav1.ConditionTrue)
	g.Expect(m.internalReadinessAction(context.Background(), rr)).To(Succeed())
	reachable := conditions.FindStatusCondition(provider, ConditionReachable)
	g.Expect(reachable.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(reachable.Reason).To(Equal("AdminConnectionFailed"))
	g.Expect(reachable.Message).To(ContainSubstring("[REDACTED]"))
	g.Expect(reachable.Message).NotTo(ContainSubstring("new-password"))
}

func TestReconcileInternalActionDoesNotReplaceLostAdminCredentials(t *testing.T) {
	g := NewWithT(t)
	provider := &infraApi.DatabaseProvider{ObjectMeta: metav1.ObjectMeta{Name: "internal"}, Spec: infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal, Internal: &infraApi.InternalProviderSpec{Namespace: "database-system"}}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "internal", Namespace: "database-system"}}
	rr := testRequest(t, testClient(t, pvc), provider)
	m := &Controller{Options: Options{cfg: &moduleconfig.Config{}}}
	err := m.reconcileInternalAction(context.Background(), rr)
	var stop odherrors.StopError
	g.Expect(errors.As(err, &stop)).To(BeTrue())
	g.Expect(stop.RequeueAfter()).To(Equal(moduleconfig.DefaultRetryInterval))
	g.Expect(rr.Resources).To(BeEmpty())
	reachable := conditions.FindStatusCondition(provider, ConditionReachable)
	g.Expect(reachable.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(reachable.Reason).To(Equal(reasonAdminSecretUnavailable))
	g.Expect(reachable.Message).To(ContainSubstring("restore Secret database-system/internal-admin"))
}

func TestReconcileInternalActionReportsMissingCertManager(t *testing.T) {
	g := NewWithT(t)
	provider := &infraApi.DatabaseProvider{ObjectMeta: metav1.ObjectMeta{Name: "internal"}, Spec: infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal, Internal: &infraApi.InternalProviderSpec{Namespace: "database-system", TLS: &infraApi.InternalProviderTLSSpec{}}}}
	rr := testRequest(t, testClient(t), provider)
	m := &Controller{Options: Options{cfg: &moduleconfig.Config{}}}
	g.Expect(m.reconcileInternalAction(context.Background(), rr)).To(Succeed())
	tlsCondition := conditions.FindStatusCondition(provider, ConditionTLSConfiguration)
	g.Expect(tlsCondition).NotTo(BeNil())
	g.Expect(tlsCondition.Status).To(Equal(metav1.ConditionFalse))
	g.Expect(tlsCondition.Reason).To(Equal("CertManagerUnavailable"))
	g.Expect(tlsCondition.Message).To(ContainSubstring("cert-manager"))
	g.Expect(rr.Resources).To(BeEmpty())
}

func TestInternalClientAuthReadinessWithoutCertManager(t *testing.T) {
	for _, tc := range []struct {
		name         string
		rolledOut    bool
		caYearOffset int
		want         metav1.ConditionStatus
		message      string
	}{
		{name: "deployed public trust", rolledOut: true, want: metav1.ConditionTrue, message: "ready for client certificate logins"},
		{name: "public trust rollout pending", want: metav1.ConditionFalse, message: "Waiting for PostgreSQL"},
		{name: "deployed public trust expired", rolledOut: true, caYearOffset: -11, want: metav1.ConditionFalse, message: "outside its validity period"},
		{name: "deployed public trust not yet valid", rolledOut: true, caYearOffset: 1, want: metav1.ConditionFalse, message: "outside its validity period"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			provider := &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "internal", UID: "deployed-client-auth-provider", Generation: 2},
				Spec: infraApi.DatabaseProviderSpec{
					Type: infraApi.ProviderTypeInternal,
					Internal: &infraApi.InternalProviderSpec{
						Namespace:  "database-system",
						TLS:        &infraApi.InternalProviderTLSSpec{},
						ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
					},
				},
			}
			ca, err := newInternalClientCA(client.ObjectKey{Name: "client-ca"}, time.Now().AddDate(tc.caYearOffset, 0, 0))
			g.Expect(err).NotTo(HaveOccurred())
			bundle, trust := pginstance.ClientAuthConfig(provider.Spec.Internal.Namespace, "internal-client-auth", ca.Data[corev1.TLSCertKey])
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: provider.Name, Namespace: bundle.Namespace, Generation: 1},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: 1, CurrentRevision: "ready", UpdateRevision: "ready", ReadyReplicas: 1, UpdatedReplicas: 1,
				},
			}
			if tc.rolledOut {
				sts.Spec.Template.Annotations = map[string]string{pginstance.ClientAuthConfigHashAnnotation: trust.ConfigHash}
			}
			cli := testClient(t, sts)
			g.Expect(controllerutil.SetControllerReference(provider, bundle, cli.Scheme())).To(Succeed())
			g.Expect(cli.Create(t.Context(), bundle)).To(Succeed())
			m := NewController(&moduleconfig.Config{})
			rr := testRequest(t, cli, provider)
			rr.Conditions.MarkTrue(dbcontroller.ConditionClientAuthReady, conditions.WithObservedGeneration(1))
			g.Expect(m.reconcileInternalAction(t.Context(), rr)).To(Succeed())
			g.Expect(rr.Resources).To(BeEmpty())
			rr.Conditions.MarkTrue(ConditionReachable)
			rr.Extensions = map[string]any{internalServerVersionKey: internalServerVersionCheck{version: postgres.Version{Major: 16}}}
			g.Expect(m.internalClientAuthReadinessAction(t.Context(), rr)).To(Succeed())

			login := conditions.FindStatusCondition(provider, dbcontroller.ConditionClientAuthReady)
			g.Expect(login).NotTo(BeNil())
			g.Expect(login.ObservedGeneration).To(Equal(provider.Generation))
			g.Expect(login.Status).To(Equal(tc.want))
			g.Expect(login.Message).To(ContainSubstring(tc.message))
			issuance := conditions.FindStatusCondition(provider, dbcontroller.ConditionClientCertificateIssuanceReady)
			g.Expect(issuance).NotTo(BeNil())
			g.Expect(issuance.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(issuance.ObservedGeneration).To(Equal(provider.Generation))
		})
	}
}

func TestInternalClientAuthReadinessWhenVersionQueryFails(t *testing.T) {
	for _, tc := range []struct {
		name             string
		rolledOut        bool
		wantStatus       metav1.ConditionStatus
		wantReason       string
		wantLoginMessage string
	}{
		{"deployed login rules", true, metav1.ConditionUnknown, dbcontroller.ReasonClientCertificatePostgresVersionUnknown, context.DeadlineExceeded.Error()},
		{"login rules rollout pending", false, metav1.ConditionFalse, dbcontroller.ReasonClientAuthNotReady, "Waiting for PostgreSQL to run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := NewWithT(t)
			provider := &infraApi.DatabaseProvider{
				ObjectMeta: metav1.ObjectMeta{Name: "internal", Generation: 2},
				Spec: infraApi.DatabaseProviderSpec{Type: infraApi.ProviderTypeInternal, Internal: &infraApi.InternalProviderSpec{
					Namespace:  "database-system",
					TLS:        &infraApi.InternalProviderTLSSpec{},
					ClientAuth: &infraApi.InternalProviderClientAuthSpec{},
				}},
			}
			const configHash = "client-trust-hash"
			sts := &appsv1.StatefulSet{
				ObjectMeta: metav1.ObjectMeta{Name: provider.Name, Namespace: provider.Spec.Internal.Namespace, Generation: 1},
				Status: appsv1.StatefulSetStatus{
					ObservedGeneration: 1, CurrentRevision: "active", UpdateRevision: "active", ReadyReplicas: 1, UpdatedReplicas: 1,
				},
			}
			if tc.rolledOut {
				sts.Spec.Template.Annotations = map[string]string{pginstance.ClientAuthConfigHashAnnotation: configHash}
			}
			adminSecret := externalAdminSecret()
			adminSecret.Name = dbcontroller.InternalAdminSecretName(provider.Name)
			pg := &fakePostgresClient{versionErr: context.DeadlineExceeded}
			m := &Controller{Options: Options{
				cfg:                   &moduleconfig.Config{},
				PostgresClientFactory: func(_ context.Context, _ postgres.Config) (postgres.Client, error) { return pg, nil },
			}}
			rr := testRequest(t, testClient(t, sts, adminSecret), provider)
			now := time.Now()
			rr.Extensions = map[string]any{clientAuthStateKey: internalClientAuthState{
				config: pginstance.ClientAuth{ConfigHash: configHash},
				cas:    []*x509.Certificate{{NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour)}},
			}}
			g.Expect(m.internalReadinessAction(t.Context(), rr)).To(Succeed())
			g.Expect(m.internalClientAuthReadinessAction(t.Context(), rr)).To(Succeed())
			g.Expect(conditions.IsStatusConditionTrue(provider, ConditionReachable)).To(BeTrue())

			login := conditions.FindStatusCondition(provider, dbcontroller.ConditionClientAuthReady)
			g.Expect(login).NotTo(BeNil())
			g.Expect(login.Status).To(Equal(tc.wantStatus))
			g.Expect(login.Reason).To(Equal(tc.wantReason))
			g.Expect(login.ObservedGeneration).To(Equal(provider.Generation))
			g.Expect(login.Message).To(ContainSubstring(tc.wantLoginMessage))
			issuance := conditions.FindStatusCondition(provider, dbcontroller.ConditionClientCertificateIssuanceReady)
			g.Expect(issuance).NotTo(BeNil())
			g.Expect(issuance.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(issuance.Message).To(ContainSubstring("PostgreSQL server version"))
			g.Expect(issuance.Message).To(ContainSubstring(context.DeadlineExceeded.Error()))
		})
	}
}

func externalProvider() *infraApi.DatabaseProvider {
	return &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "external"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Namespace: "database-system", Name: "external-admin"},
			},
		},
	}
}

func externalAdminSecret() *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "external-admin", Namespace: "database-system"},
		Data: map[string][]byte{
			postgres.SecretKeyHost:     []byte("postgres.example.test"),
			postgres.SecretKeyPort:     []byte("5432"),
			postgres.SecretKeyUser:     []byte("admin"),
			postgres.SecretKeyPassword: []byte("secret"),
			postgres.SecretKeyDatabase: []byte("postgres"),
			postgres.SecretKeySSLMode:  []byte(postgres.SSLModeRequire),
		},
	}
}

func testClient(t *testing.T, objects ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(objects...).Build()
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme,
		appsv1.AddToScheme,
		networkingv1.AddToScheme,
		infraApi.AddToScheme,
		configv1.AddToScheme,
		apiextensionsv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	return scheme
}

func testRequest(t *testing.T, cli client.Client, provider *infraApi.DatabaseProvider) *odhtypes.ReconciliationRequest {
	t.Helper()
	aggregator, err := conditions.NewAggregator(
		fwapi.ConditionTypeReady,
		conditions.Dependent(fwapi.ConditionType(ConditionReachable), conditions.HealthyWhenTrue),
		conditions.Dependent(fwapi.ConditionType(ConditionTLSConfiguration), conditions.HealthyWhenTrue),
	)
	if err != nil {
		t.Fatal(err)
	}
	return &odhtypes.ReconciliationRequest{
		Client:     cli,
		Conditions: conditions.NewManager(provider, aggregator),
		Instance:   provider,
	}
}

type fakePostgresClient struct {
	version    int
	pingErr    error
	versionErr error
}

func (c *fakePostgresClient) Config() postgres.Config { return postgres.Config{} }
func (c *fakePostgresClient) Close()                  {}
func (c *fakePostgresClient) Ping(context.Context) error {
	return c.pingErr
}
func (c *fakePostgresClient) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (c *fakePostgresClient) Query(context.Context, string, ...any) (postgres.Rows, error) {
	return nil, errors.New("unexpected query")
}
func (c *fakePostgresClient) QueryRow(context.Context, string, ...any) (pgx.Row, error) {
	return fakePostgresRow{version: c.version}, c.versionErr
}

type fakePostgresRow struct{ version int }

func (r fakePostgresRow) Scan(dest ...any) error {
	if len(dest) != 1 {
		return errors.New("unexpected scan arguments")
	}
	version, ok := dest[0].(*int)
	if !ok {
		return errors.New("unexpected scan target")
	}
	*version = r.version
	return nil
}
