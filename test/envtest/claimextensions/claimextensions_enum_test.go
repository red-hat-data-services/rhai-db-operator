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

// Package claimextensions verifies CRD validation at the apiserver:
// extension enums, DatabaseClaim auth.method immutability, and External
// clientAuth issuer scope.
package claimextensions

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/go-logr/logr"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	modulemanager "github.com/opendatahub-io/opendatahub-db-operator/pkg/manager"
)

func startClaimCRDEnv(t *testing.T) (context.Context, client.Client) {
	t.Helper()
	g := NewWithT(t)
	ctrl.SetLogger(logr.Discard())

	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}
	restCfg, err := env.Start()
	g.Expect(err).NotTo(HaveOccurred(),
		"starting envtest -- KUBEBUILDER_ASSETS must point at a directory with etcd/kube-apiserver "+
			"(see `setup-envtest use -p path`); `make test-envtest` sets this up automatically")
	t.Cleanup(func() {
		g.Expect(env.Stop()).To(Succeed())
	})

	scheme, err := modulemanager.NewScheme()
	g.Expect(err).NotTo(HaveOccurred())
	cli, err := client.New(restCfg, client.Options{Scheme: scheme})
	g.Expect(err).NotTo(HaveOccurred())

	ctx := t.Context()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "claim-extensions-test"}}
	g.Expect(cli.Create(ctx, ns)).To(Succeed())

	return ctx, cli
}

func TestClaimExtensionsEnum_AllowsVectorOnBothKinds(t *testing.T) {
	g := NewWithT(t)
	ctx, cli := startClaimCRDEnv(t)

	dc := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "dc-vector", Namespace: "claim-extensions-test"},
		Spec: infraApi.DatabaseClaimSpec{
			Extensions: []string{"vector"},
		},
	}
	g.Expect(cli.Create(ctx, dc)).To(Succeed())

	sc := &infraApi.SchemaClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "sc-vector", Namespace: "claim-extensions-test"},
		Spec: infraApi.SchemaClaimSpec{
			Extensions: []string{"vector"},
		},
	}
	g.Expect(cli.Create(ctx, sc)).To(Succeed())
}

func TestClaimExtensionsEnum_DeniesUnsupportedOnBothKinds(t *testing.T) {
	g := NewWithT(t)
	ctx, cli := startClaimCRDEnv(t)

	dc := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "dc-postgis", Namespace: "claim-extensions-test"},
		Spec: infraApi.DatabaseClaimSpec{
			Extensions: []string{"postgis"},
		},
	}
	err := cli.Create(ctx, dc)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)).To(BeTrue(),
		"expected Invalid/BadRequest from OpenAPI Enum, got: %v", err)
	g.Expect(err.Error()).To(Or(
		ContainSubstring("postgis"),
		ContainSubstring("Unsupported value"),
		ContainSubstring("enum"),
	))

	sc := &infraApi.SchemaClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "sc-postgis", Namespace: "claim-extensions-test"},
		Spec: infraApi.SchemaClaimSpec{
			Extensions: []string{"postgis"},
		},
	}
	err = cli.Create(ctx, sc)
	g.Expect(err).To(HaveOccurred())
	g.Expect(apierrors.IsInvalid(err) || apierrors.IsBadRequest(err)).To(BeTrue(),
		"expected Invalid/BadRequest from OpenAPI Enum, got: %v", err)
	g.Expect(err.Error()).To(Or(
		ContainSubstring("postgis"),
		ContainSubstring("Unsupported value"),
		ContainSubstring("enum"),
	))
}

func TestDatabaseClaimAuthMethod_EffectiveValueIsImmutable(t *testing.T) {
	g := NewWithT(t)
	ctx, cli := startClaimCRDEnv(t)
	ns := "claim-extensions-test"

	omit := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "omit-auth", Namespace: ns},
	}
	g.Expect(cli.Create(ctx, omit)).To(Succeed())
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(omit), omit)).To(Succeed())
	g.Expect(omit.Spec.Auth).To(BeNil())

	// Setting the explicit default does not change the effective method.
	omit.Spec.Auth = &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthPassword}
	g.Expect(cli.Update(ctx, omit)).To(Succeed())

	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(omit), omit)).To(Succeed())
	omit.Spec.Auth.Method = infraApi.DatabaseClaimAuthClientCertificate
	err := cli.Update(ctx, omit)
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "switching to ClientCertificate must be rejected, got: %v", err)
	g.Expect(err.Error()).To(ContainSubstring("auth.method"))

	cert := &infraApi.DatabaseClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-auth", Namespace: ns},
		Spec: infraApi.DatabaseClaimSpec{
			Auth: &infraApi.DatabaseClaimAuthSpec{Method: infraApi.DatabaseClaimAuthClientCertificate},
		},
	}
	g.Expect(cli.Create(ctx, cert)).To(Succeed())
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(cert), cert)).To(Succeed())
	cert.Spec.Auth.Method = infraApi.DatabaseClaimAuthPassword
	err = cli.Update(ctx, cert)
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "switching back to Password must be rejected, got: %v", err)
	g.Expect(err.Error()).To(ContainSubstring("auth.method"))

	gvk := infraApi.GroupVersion.WithKind(infraApi.DatabaseClaimKind)

	certObj := &unstructured.Unstructured{}
	certObj.SetGroupVersionKind(gvk)
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(cert), certObj)).To(Succeed())
	unstructured.RemoveNestedField(certObj.Object, "spec")
	err = cli.Update(ctx, certObj)
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(),
		"removing spec from a ClientCertificate claim must be rejected, got: %v", err)
	g.Expect(err.Error()).To(ContainSubstring("auth.method"))

	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(cert), certObj)).To(Succeed())
	g.Expect(unstructured.SetNestedMap(certObj.Object, map[string]any{}, "spec")).To(Succeed())
	err = cli.Update(ctx, certObj)
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(),
		"clearing spec on a ClientCertificate claim must be rejected, got: %v", err)
	g.Expect(err.Error()).To(ContainSubstring("auth.method"))

	// Introducing ClientCertificate on a Password claim by adding spec must fail.
	passwordObj := &unstructured.Unstructured{}
	passwordObj.SetGroupVersionKind(gvk)
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(omit), passwordObj)).To(Succeed())
	unstructured.RemoveNestedField(passwordObj.Object, "spec")
	g.Expect(cli.Update(ctx, passwordObj)).To(Succeed(),
		"removing spec from a Password claim must remain valid")
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(omit), passwordObj)).To(Succeed())
	g.Expect(unstructured.SetNestedMap(passwordObj.Object, map[string]any{
		"auth": map[string]any{"method": string(infraApi.DatabaseClaimAuthClientCertificate)},
	}, "spec")).To(Succeed())
	err = cli.Update(ctx, passwordObj)
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(),
		"introducing ClientCertificate via spec must be rejected, got: %v", err)
	g.Expect(err.Error()).To(ContainSubstring("auth.method"))

	// SchemaClaim has no auth field; the apiserver drops it.
	schema := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": infraApi.GroupVersion.String(),
		"kind":       infraApi.SchemaClaimKind,
		"metadata": map[string]any{
			"name":      "sc-auth",
			"namespace": ns,
		},
		"spec": map[string]any{
			"auth": map[string]any{"method": "ClientCertificate"},
		},
	}}
	g.Expect(cli.Create(ctx, schema)).To(Succeed())
	got := &unstructured.Unstructured{}
	got.SetGroupVersionKind(schema.GroupVersionKind())
	g.Expect(cli.Get(ctx, client.ObjectKeyFromObject(schema), got)).To(Succeed())
	_, found, err := unstructured.NestedFieldNoCopy(got.Object, "spec", "auth")
	g.Expect(err).NotTo(HaveOccurred())
	g.Expect(found).To(BeFalse(), "SchemaClaim must not retain auth")
}

func TestExternalClientAuth_RejectsClusterIssuer(t *testing.T) {
	g := NewWithT(t)
	ctx, cli := startClaimCRDEnv(t)

	cluster := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg-cluster"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Name: "admin", Namespace: "ns"},
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{Name: "pg-client-ca", Kind: "ClusterIssuer"},
				},
			},
		},
	}
	err := cli.Create(ctx, cluster)
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "ClusterIssuer clientAuth must be rejected, got: %v", err)
	g.Expect(err.Error()).To(ContainSubstring("Issuer"))

	namespaced := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg-issuer"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Name: "admin", Namespace: "ns"},
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{Name: "pg-client-ca"},
				},
			},
		},
	}
	g.Expect(cli.Create(ctx, namespaced)).To(Succeed())
}

func TestExternalClientAuth_RejectsNonCertManagerGroup(t *testing.T) {
	g := NewWithT(t)
	ctx, cli := startClaimCRDEnv(t)

	wrongGroup := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg-wrong-group"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Name: "admin", Namespace: "ns"},
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{
						Name:  "pg-client-ca",
						Group: "weird.example.io",
					},
				},
			},
		},
	}
	err := cli.Create(ctx, wrongGroup)
	g.Expect(apierrors.IsInvalid(err)).To(BeTrue(), "non-cert-manager group must be rejected, got: %v", err)
	g.Expect(err.Error()).To(ContainSubstring("cert-manager.io"))

	explicit := &infraApi.DatabaseProvider{
		ObjectMeta: metav1.ObjectMeta{Name: "shared-pg-cert-manager-group"},
		Spec: infraApi.DatabaseProviderSpec{
			Type: infraApi.ProviderTypeExternal,
			External: &infraApi.ExternalProviderSpec{
				ConnectionSecretRef: corev1.SecretReference{Name: "admin", Namespace: "ns"},
				ClientAuth: &infraApi.ExternalProviderClientAuthSpec{
					IssuerRef: infraApi.CertManagerIssuerRef{
						Name:  "pg-client-ca",
						Group: "cert-manager.io",
					},
				},
			},
		},
	}
	g.Expect(cli.Create(ctx, explicit)).To(Succeed())
}
