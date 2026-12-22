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
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"maps"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
	Namespace  string
	IssuerRef  infraApi.CertManagerIssuerRef
	CARevision string
	CAAttempt  string
}

// InternalClientCARevisionAnnotation identifies the active signing CA on the
// provider's public trust ConfigMap.
const InternalClientCARevisionAnnotation = "db.infrastructure.opendatahub.io/client-ca-revision"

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
		Namespace: operatorNamespace,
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
// Callers that need Issuer fields (for example CA secretName) should reuse
// the returned object instead of fetching the Issuer again.
func GetClientCertificateIssuer(
	ctx context.Context,
	reader client.Reader,
	resolved ClientCertificateIssuer,
) (*unstructured.Unstructured, error) {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(issuerGVK(resolved.IssuerRef))

	key := client.ObjectKey{Name: resolved.IssuerRef.Name, Namespace: resolved.Namespace}

	err := reader.Get(ctx, key, obj)
	if apierrors.IsNotFound(err) {
		return nil, claimerrors.IssuerNotFound{
			Name:      resolved.IssuerRef.Name,
			Namespace: key.Namespace,
			Kind:      resolved.IssuerRef.Kind,
		}
	}
	if err != nil {
		return nil, fmt.Errorf("getting %s %q: %w", resolved.IssuerRef.Kind, key.String(), err)
	}
	return obj, nil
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
	uris := []any{clientCertificateURI(claim.UID)}
	if issuer.CARevision != "" {
		// cert-manager reissues on a URI SAN change, even with the same Issuer
		// and issuance Secret. The claim's original identity stays in the leaf.
		uri := clientCARevisionURI(issuer.CARevision)
		if issuer.CAAttempt != "" {
			uri += ":" + issuer.CAAttempt
		}
		uris = append(uris, uri)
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
			"uris":       uris,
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

func clientCARevisionURI(revision string) string {
	return "urn:opendatahub:client-ca:" + revision
}

func clientCARevisionAttempt(uri, revision string) (string, bool) {
	base := clientCARevisionURI(revision)
	if uri == base {
		return "", true
	}
	return strings.CutPrefix(uri, base+":")
}

// InternalClientCertificateAttempt keeps the last requested attempt unless the
// issuance Secret contains its leaf signed by a different CA. Changing the URI
// for that response asks cert-manager to reissue even if the signer cache lagged.
func InternalClientCertificateAttempt(
	ctx context.Context, reader client.Reader, uid types.UID, issuer ClientCertificateIssuer, caPEM []byte,
) (string, error) {
	if issuer.CARevision == "" || uid == "" {
		return "", nil
	}
	key := client.ObjectKey{Namespace: issuer.Namespace, Name: ClientCertificateName(uid)}
	cert := &unstructured.Unstructured{}
	cert.SetGroupVersionKind(gvk.CertManagerCertificate)
	if err := reader.Get(ctx, key, cert); err != nil {
		return "", client.IgnoreNotFound(err)
	}
	uris, _, err := unstructured.NestedStringSlice(cert.Object, "spec", "uris")
	if err != nil {
		return "", fmt.Errorf("reading Certificate %s URI SANs: %w", key, err)
	}
	for _, uri := range uris {
		attempt, ok := clientCARevisionAttempt(uri, issuer.CARevision)
		if !ok {
			continue
		}
		issuance := &corev1.Secret{}
		if err := reader.Get(ctx, key, issuance); err != nil {
			return attempt, client.IgnoreNotFound(err)
		}
		leaf := parsePEMCertificate(issuance.Data[postgres.SecretKeyTLSCert])
		root := parsePEMCertificate(caPEM)
		if leaf == nil || root == nil || leaf.Subject.CommonName != RoleNameForClientCertificate(uid) {
			return attempt, nil
		}
		for _, issuedURI := range leaf.URIs {
			if issuedURI.String() == uri &&
				(!bytes.Equal(leaf.RawIssuer, root.RawSubject) || leaf.CheckSignatureFrom(root) != nil) {
				return fmt.Sprintf("%x", sha256.Sum256(leaf.Raw)), nil
			}
		}
		return attempt, nil
	}
	return "", nil
}

// ClientCertificateHasCARevision reports whether cert-manager issued a leaf
// with the requested CA revision, including when the same key signed both CAs.
func ClientCertificateHasCARevision(certPEM []byte, revision string) bool {
	leaf := parsePEMCertificate(certPEM)
	if leaf == nil {
		return false
	}
	for _, uri := range leaf.URIs {
		if _, ok := clientCARevisionAttempt(uri.String(), revision); ok {
			return true
		}
	}
	return false
}

// LoadInternalClientAuthConfig reads the provider-owned public trust and HBA
// even while the signing Secret or cert-manager API is unavailable.
func LoadInternalClientAuthConfig(
	ctx context.Context, reader client.Reader, provider *infraApi.DatabaseProvider, operatorNamespace string,
) (*corev1.ConfigMap, error) {
	key := client.ObjectKey{
		Namespace: InternalNamespace(provider, operatorNamespace),
		Name:      InternalClientAuthConfigMapName(provider.Name),
	}
	config := &corev1.ConfigMap{}
	if err := reader.Get(ctx, key, config); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	if !metav1.IsControlledBy(config, provider) {
		return nil, nil
	}
	return config, nil
}

// InternalClientCAPEM returns the trust PostgreSQL uses to verify client leaves.
func InternalClientCAPEM(
	ctx context.Context, reader client.Reader, provider *infraApi.DatabaseProvider, operatorNamespace string,
) ([]byte, error) {
	config, err := LoadInternalClientAuthConfig(ctx, reader, provider, operatorNamespace)
	if err != nil {
		return nil, fmt.Errorf("reading Internal PostgreSQL client trust: %w", err)
	}
	if config == nil || config.Data[postgres.SecretKeyCA] == "" {
		return nil, claimerrors.CertificateNotReady{Detail: "Internal PostgreSQL client CA trust is unavailable"}
	}
	caPEM := []byte(config.Data[postgres.SecretKeyCA])
	if _, err := issuerCARoots(caPEM); err != nil {
		return nil, err
	}
	return caPEM, nil
}

// ClientCertificateIssuerCAPEM loads the CA certificate PEM from issuerObj's
// spec.ca.secretName Secret (tls.crt). Pass the Issuer already returned by
// GetClientCertificateIssuer; this function does not re-fetch it. A missing
// or empty CA Secret is CertificateNotReady so the claim waits. The returned
// PEM may contain a bundle; callers that verify leaves must use only the
// first certificate as the trust anchor (see ValidateClientCertificatePair).
func ClientCertificateIssuerCAPEM(
	ctx context.Context,
	reader client.Reader,
	issuerObj *unstructured.Unstructured,
) ([]byte, error) {
	if issuerObj == nil {
		return nil, claimerrors.CertificateNotReady{Detail: "Issuer object is required"}
	}
	issuerKey := client.ObjectKeyFromObject(issuerObj)

	secretName, found, err := unstructured.NestedString(issuerObj.Object, "spec", "ca", "secretName")
	if err != nil {
		return nil, fmt.Errorf("reading Issuer %q CA secretName: %w", issuerKey.String(), err)
	}
	if !found || secretName == "" {
		return nil, claimerrors.CertificateNotReady{
			Detail: "Issuer has no spec.ca.secretName; inspect Issuer " + issuerKey.Namespace + "/" + issuerKey.Name,
		}
	}

	caSecret := &corev1.Secret{}
	caKey := client.ObjectKey{Namespace: issuerObj.GetNamespace(), Name: secretName}
	if err := reader.Get(ctx, caKey, caSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, claimerrors.CertificateNotReady{
				Detail: "Issuer CA Secret not found; inspect Secret " + caKey.Namespace + "/" + caKey.Name,
			}
		}
		return nil, fmt.Errorf("getting Issuer CA Secret %q: %w", caKey.String(), err)
	}
	caPEM := caSecret.Data[postgres.SecretKeyTLSCert]
	if len(caPEM) == 0 {
		return nil, claimerrors.CertificateNotReady{
			Detail: "Issuer CA Secret is missing tls.crt; inspect Secret " + caKey.Namespace + "/" + caKey.Name,
		}
	}
	if _, err := issuerCARoots(caPEM); err != nil {
		return nil, err
	}
	return caPEM, nil
}

// ValidateClientCertificatePair reports whether certPEM/keyPEM are a matching
// pair, currently valid, issued for role (the PostgreSQL login / CN), and
// signed by the current Issuer CA. When caPEM is a multi-certificate PEM
// bundle, only the first certificate is the trust anchor (the signing CA
// must come first in the Issuer CA Secret's tls.crt).
func ValidateClientCertificatePair(certPEM, keyPEM []byte, role string, caPEM []byte) error {
	roots, err := issuerCARoots(caPEM)
	return validateClientCertificatePair(certPEM, keyPEM, role, roots, err)
}

// ValidateInternalClientCertificatePair checks an already published credential
// against all roots PostgreSQL trusts during Internal CA replacement.
func ValidateInternalClientCertificatePair(certPEM, keyPEM []byte, role string, caPEM []byte) error {
	roots := x509.NewCertPool()
	var err error
	if !roots.AppendCertsFromPEM(caPEM) {
		err = claimerrors.CertificateInvalid{Detail: "Internal PostgreSQL client CA trust is not parseable"}
	}
	return validateClientCertificatePair(certPEM, keyPEM, role, roots, err)
}

func validateClientCertificatePair(certPEM, keyPEM []byte, role string, roots *x509.CertPool, trustErr error) error {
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
	if trustErr != nil {
		return trustErr
	}
	if _, err := leaf.Verify(x509.VerifyOptions{
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}); err != nil {
		return claimerrors.CertificateInvalid{Detail: "leaf certificate is not signed by the current issuer CA"}
	}
	return nil
}

// issuerCARoots builds a root pool from only the first PEM certificate in
// caPEM. Later certificates in a bundle are ignored so a leaf signed by an
// ancestor (or sibling) CA in the same Secret does not verify.
func issuerCARoots(caPEM []byte) (*x509.CertPool, error) {
	if len(caPEM) == 0 {
		return nil, claimerrors.CertificateNotReady{}
	}
	cert := parsePEMCertificate(caPEM)
	if cert == nil {
		return nil, claimerrors.CertificateInvalid{Detail: "issuer CA is not a parseable PEM certificate"}
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	return roots, nil
}

func parsePEMCertificate(certPEM []byte) *x509.Certificate {
	block, _ := pem.Decode(certPEM)
	if block == nil || block.Type != "CERTIFICATE" {
		return nil
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil
	}
	return cert
}
