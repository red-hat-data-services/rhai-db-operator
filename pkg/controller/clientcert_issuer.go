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

package controller

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"maps"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/controller/claimerrors"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/labels"
)

// ClientCertificateIssuer is the cert-manager Issuer a ClientCertificate
// DatabaseClaim should request from, and the namespace where that Certificate
// is created.
type ClientCertificateIssuer struct {
	Namespace string
	IssuerRef infraApi.CertManagerIssuerRef
}

// ResolveClientCertificateIssuer returns the issuance namespace and issuer
// for a ClientCertificate claim against provider. Password claims must not
// call this. A missing clientAuth opt-in or missing Internal server TLS is
// ClientCertificateNotSupported.
func ResolveClientCertificateIssuer(
	provider *infraApi.DatabaseProvider,
	operatorNamespace string,
) (ClientCertificateIssuer, error) {
	if provider == nil {
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Detail: "no DatabaseProvider is bound",
		}
	}

	switch provider.Spec.Type {
	case infraApi.ProviderTypeInternal:
		return resolveInternalClientCertificateIssuer(provider, operatorNamespace)
	case infraApi.ProviderTypeExternal:
		return resolveExternalClientCertificateIssuer(provider, operatorNamespace)
	default:
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Provider: provider.Name,
			Detail:   fmt.Sprintf("unsupported provider type %q", provider.Spec.Type),
		}
	}
}

func resolveInternalClientCertificateIssuer(
	provider *infraApi.DatabaseProvider,
	operatorNamespace string,
) (ClientCertificateIssuer, error) {
	internal := provider.Spec.Internal
	if internal == nil {
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Provider: provider.Name,
			Detail:   "spec.internal is required",
		}
	}
	if internal.ClientAuth == nil {
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Provider: provider.Name,
			Detail:   "spec.internal.clientAuth is not set",
		}
	}
	if internal.TLS == nil {
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Provider: provider.Name,
			Detail:   "server TLS is not enabled",
		}
	}

	return ClientCertificateIssuer{
		Namespace: InternalNamespace(provider, operatorNamespace),
		IssuerRef: normalizeIssuerRef(infraApi.CertManagerIssuerRef{
			Name: InternalClientCAIssuerName(provider.Name),
		}),
	}, nil
}

func resolveExternalClientCertificateIssuer(
	provider *infraApi.DatabaseProvider,
	operatorNamespace string,
) (ClientCertificateIssuer, error) {
	external := provider.Spec.External
	if external == nil {
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Provider: provider.Name,
			Detail:   "spec.external is required",
		}
	}
	if external.ClientAuth == nil {
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Provider: provider.Name,
			Detail:   "spec.external.clientAuth is not set",
		}
	}
	if external.ClientAuth.IssuerRef.Name == "" {
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Provider: provider.Name,
			Detail:   "spec.external.clientAuth.issuerRef.name is required",
		}
	}

	ref := normalizeIssuerRef(external.ClientAuth.IssuerRef)
	if ref.Kind != gvk.CertManagerIssuer.Kind {
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Provider: provider.Name,
			Detail:   "spec.external.clientAuth.issuerRef.kind must be Issuer",
		}
	}
	if ref.Group != gvk.CertManagerIssuer.Group {
		return ClientCertificateIssuer{}, claimerrors.ClientCertificateNotSupported{
			Provider: provider.Name,
			Detail:   "spec.external.clientAuth.issuerRef.group must be cert-manager.io",
		}
	}

	return ClientCertificateIssuer{
		Namespace: operatorNamespace,
		IssuerRef: ref,
	}, nil
}

func normalizeIssuerRef(ref infraApi.CertManagerIssuerRef) infraApi.CertManagerIssuerRef {
	if ref.Kind == "" {
		ref.Kind = gvk.CertManagerIssuer.Kind
	}
	if ref.Group == "" {
		ref.Group = gvk.CertManagerIssuer.Group
	}
	return ref
}

func issuerGVK(ref infraApi.CertManagerIssuerRef) schema.GroupVersionKind {
	return schema.GroupVersionKind{
		Group:   ref.Group,
		Version: gvk.CertManagerIssuer.Version,
		Kind:    ref.Kind,
	}
}

// RequireClientCertificateServerTrust reports whether cfg can back
// sslmode=verify-full. Missing ca.crt is ClientCertificateTLSNotReady so the
// claim waits while TLS is still provisioning. A nonempty bundle that is not
// parseable is ClientCertificateServerTrustInvalid.
func RequireClientCertificateServerTrust(providerName string, cfg postgres.Config) error {
	if cfg.SSLRootCert == "" {
		return claimerrors.ClientCertificateTLSNotReady{Provider: providerName}
	}
	if !x509.NewCertPool().AppendCertsFromPEM([]byte(cfg.SSLRootCert)) {
		return claimerrors.ClientCertificateServerTrustInvalid{Provider: providerName}
	}
	return nil
}

// GetClientCertificateIssuer loads the resolved namespaced Issuer.
// NotFound becomes IssuerNotFound so the claim can wait and requeue.
func GetClientCertificateIssuer(
	ctx context.Context,
	reader client.Reader,
	resolved ClientCertificateIssuer,
) error {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(issuerGVK(resolved.IssuerRef))

	key := client.ObjectKey{Name: resolved.IssuerRef.Name, Namespace: resolved.Namespace}

	err := reader.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) {
		return claimerrors.IssuerNotFound{
			Name:      resolved.IssuerRef.Name,
			Namespace: key.Namespace,
			Kind:      resolved.IssuerRef.Kind,
		}
	}
	if err != nil {
		return fmt.Errorf("getting %s %q: %w", resolved.IssuerRef.Kind, key.String(), err)
	}
	return nil
}

// ClientCertificateIssuanceBlocker returns a short cert-manager reason when
// issuance is stuck. Empty means the Secret is still pending (including
// Certificate Ready=False/Issuing). Get errors other than NotFound are
// ignored so a status read cannot masquerade as an issuance failure.
func ClientCertificateIssuanceBlocker(
	ctx context.Context,
	reader client.Reader,
	issuer ClientCertificateIssuer,
	certificateName string,
) string {
	if reader == nil || issuer.Namespace == "" || certificateName == "" {
		return ""
	}

	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(gvk.CertManagerCertificate)
	if err := reader.Get(ctx, client.ObjectKey{Name: certificateName, Namespace: issuer.Namespace}, cert); err == nil {
		if detail := certificateIssuanceBlocker(cert); detail != "" {
			return detail
		}
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(issuerGVK(issuer.IssuerRef))
	key := client.ObjectKey{Name: issuer.IssuerRef.Name, Namespace: issuer.Namespace}
	if err := reader.Get(ctx, key, obj); err != nil {
		return ""
	}
	return issuerIssuanceBlocker(obj)
}

const certManagerConditionFalse = "False"

func certificateIssuanceBlocker(cert *unstructured.Unstructured) string {
	status, reason := conditionByType(cert, "Issuing")
	failed, _, _ := unstructured.NestedInt64(cert.Object, "status", "failedIssuanceAttempts")
	// Issuing=False with reason Issued is a successful issue, not a failure.
	if status == certManagerConditionFalse && reason != "Issued" && (failed > 0 || reason != "") {
		return formatIssuanceBlocker("Certificate", reason, cert)
	}
	if failed > 0 {
		return formatIssuanceBlocker("Certificate", "Failed", cert)
	}
	return ""
}

func issuerIssuanceBlocker(issuer *unstructured.Unstructured) string {
	status, reason := conditionByType(issuer, "Ready")
	if status != certManagerConditionFalse {
		return ""
	}
	return formatIssuanceBlocker("Issuer", reason, issuer)
}

func conditionByType(obj *unstructured.Unstructured, condType string) (status, reason string) {
	conds, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, cond := range conds {
		fields, ok := cond.(map[string]any)
		if !ok {
			continue
		}
		if fields["type"] != condType {
			continue
		}
		status, _ = fields["status"].(string)
		reason, _ = fields["reason"].(string)
		return status, reason
	}
	return "", ""
}

// formatIssuanceBlocker keeps claim status free of signer condition
// messages (Secret names, keypair errors). Reason plus kind/ns/name is
// enough for an admin to inspect the Issuer or Certificate.
func formatIssuanceBlocker(kind, reason string, obj *unstructured.Unstructured) string {
	ref := obj.GetNamespace() + "/" + obj.GetName()
	if reason == "" {
		return kind + " is not ready; inspect " + kind + " " + ref
	}
	return kind + " " + reason + "; inspect " + kind + " " + ref
}

// DesiredClientCertificate is the cert-manager Certificate for a
// ClientCertificate DatabaseClaim. It has no ownerRef: the object lives in
// the issuance namespace, which may differ from the claim namespace.
func DesiredClientCertificate(
	claim *infraApi.DatabaseClaim,
	issuer ClientCertificateIssuer,
) *unstructured.Unstructured {
	if claim == nil || claim.UID == "" || issuer.Namespace == "" || issuer.IssuerRef.Name == "" {
		return nil
	}

	name := ClientCertificateName(claim.UID)
	ref := normalizeIssuerRef(issuer.IssuerRef)
	claimLabels := map[string]any{
		labels.ManagedBy:      labels.ManagedByValue,
		labels.ClaimNamespace: claim.Namespace,
		labels.ClaimUID:       string(claim.UID),
	}
	// Claim names may exceed the 63-character label-value limit.
	claimAnnotations := map[string]any{
		labels.ClaimName: claim.Name,
	}

	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": gvk.CertManagerCertificate.GroupVersion().String(),
		"kind":       gvk.CertManagerCertificate.Kind,
		"metadata": map[string]any{
			"name":        name,
			"namespace":   issuer.Namespace,
			"labels":      maps.Clone(claimLabels),
			"annotations": maps.Clone(claimAnnotations),
		},
		"spec": map[string]any{
			"secretName": name,
			"secretTemplate": map[string]any{
				"labels":      maps.Clone(claimLabels),
				"annotations": maps.Clone(claimAnnotations),
			},
			"commonName": RoleNameForClientCertificate(claim.UID),
			"uris":       []any{clientCertificateURI(claim.UID)},
			"usages":     []any{"client auth"},
			"privateKey": map[string]any{
				"rotationPolicy": "Always",
			},
			"issuerRef": map[string]any{
				"name":  ref.Name,
				"kind":  ref.Kind,
				"group": ref.Group,
			},
		},
	}}
}

func clientCertificateURI(uid types.UID) string {
	return "urn:opendatahub:databaseclaim:" + string(uid)
}

// ValidateClientCertificatePair reports whether certPEM/keyPEM are a matching
// pair, currently valid, and issued for role (the PostgreSQL login / CN).
func ValidateClientCertificatePair(certPEM, keyPEM []byte, role string) error {
	if len(certPEM) == 0 || len(keyPEM) == 0 {
		return claimerrors.CertificateNotReady{}
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return claimerrors.CertificateInvalid{Detail: "tls.crt and tls.key are not a matching pair"}
	}
	if len(pair.Certificate) == 0 {
		return claimerrors.CertificateInvalid{Detail: "tls.crt is empty"}
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return claimerrors.CertificateInvalid{Detail: "tls.crt is not a valid certificate"}
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || !now.Before(leaf.NotAfter) {
		return claimerrors.CertificateInvalid{Detail: "leaf certificate is not currently valid"}
	}
	if leaf.Subject.CommonName != role {
		return claimerrors.CertificateInvalid{Detail: "certificate commonName does not match the claim role"}
	}
	return nil
}
