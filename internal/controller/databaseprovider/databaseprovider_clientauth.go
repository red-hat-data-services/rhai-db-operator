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
	"bytes"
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
	"slices"
	"time"

	fwapi "github.com/opendatahub-io/odh-platform-utilities/framework/api"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	odhtypes "github.com/opendatahub-io/odh-platform-utilities/framework/controller/types"
	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	dbcontroller "github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/controller/claimerrors"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	pginstance "github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres/instance"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/labels"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	certPEMBlockType         = "CERTIFICATE"
	clientAuthStateKey       = "databaseprovider.clientAuth"
	clientAuthVersionPending = "Waiting to verify the PostgreSQL server version"
)

type internalClientAuthState struct {
	config     pginstance.ClientAuth
	cas        []*x509.Certificate
	caRevision string
	blocker    string
}

func (m *Controller) reconcileInternalClientAuth(ctx context.Context, rr *odhtypes.ReconciliationRequest, provider *infraApi.DatabaseProvider) (internalClientAuthState, error) {
	if !internalTLSEnabled(provider) {
		return internalClientAuthState{blocker: "Enable spec.internal.tls to configure PostgreSQL client authentication"}, nil
	}

	namespace := dbcontroller.OperatorNamespace(m.cfg)
	state, trustEstablished, err := loadAppliedClientAuth(ctx, rr.Client, provider, namespace)
	if err != nil {
		return state, err
	}

	issuerName := dbcontroller.InternalClientCAIssuerName(provider.Name)
	secretKey := client.ObjectKey{Namespace: namespace, Name: issuerName + "-key"}
	issuerKey := client.ObjectKey{Namespace: namespace, Name: issuerName}
	issuer := &unstructured.Unstructured{}
	issuer.SetGroupVersionKind(gvk.CertManagerIssuer)
	err = rr.Client.Get(ctx, issuerKey, issuer)
	if client.IgnoreNotFound(err) != nil {
		return state, fmt.Errorf("reading Internal client CA Issuer: %w", err)
	}
	// The Issuer or applied trust identifies an established CA. Replacing a lost key would
	// switch PostgreSQL's trust before cert-manager has reissued existing leaves.
	ca, err := ensureInternalClientCA(ctx, rr.Client, secretKey, provider, trustEstablished || issuer.GetResourceVersion() != "")
	if apierrors.IsNotFound(err) {
		state.blocker = fmt.Sprintf("Restore the Internal client CA signing Secret %s", secretKey)
		return state, nil
	}
	if err != nil {
		return state, err
	}
	if !metav1.IsControlledBy(ca, provider) {
		state.blocker = fmt.Sprintf("Internal client CA signing Secret %s is not owned by this provider", secretKey)
		return state, nil
	}
	root, err := validateInternalClientCA(ca, time.Now())
	if err != nil {
		state.blocker = fmt.Sprintf("Internal client CA signing Secret %s: %s", secretKey, err)
		return state, nil
	}

	revision := fmt.Sprintf("%x", sha256.Sum256(root.Raw))
	cas := desiredInternalClientCAs(ctx, rr.Client, provider, state, root, revision)
	publicCA := encodeClientCAs(cas)
	config, clientAuth := pginstance.ClientAuthConfig(dbcontroller.InternalNamespace(provider, namespace),
		dbcontroller.InternalClientAuthConfigMapName(provider.Name), publicCA)
	config.Annotations = map[string]string{dbcontroller.InternalClientCARevisionAnnotation: revision}
	desiredIssuer := desiredClientCAIssuer(issuerKey, secretKey.Name)
	if err := controllerutil.SetControllerReference(provider, desiredIssuer, rr.Client.Scheme()); err != nil {
		return state, fmt.Errorf("setting Internal client CA Issuer owner: %w", err)
	}
	if err := rr.AddResources(desiredIssuer, config); err != nil {
		return state, fmt.Errorf("adding Internal client authentication resources: %w", err)
	}
	state.config = clientAuth
	state.cas = cas
	state.caRevision = revision
	if !clientCAIssuerReady(issuer, secretKey.Name, provider) {
		state.blocker = fmt.Sprintf("Waiting for cert-manager Issuer %s to be Ready", issuerKey)
	}
	return state, nil
}

func loadAppliedClientAuth(ctx context.Context, reader client.Reader, provider *infraApi.DatabaseProvider, operatorNamespace string) (internalClientAuthState, bool, error) {
	applied, err := dbcontroller.LoadInternalClientAuthConfig(ctx, reader, provider, operatorNamespace)
	if err != nil {
		return internalClientAuthState{}, false, fmt.Errorf("reading applied Internal client authentication config: %w", err)
	}
	if applied == nil {
		return internalClientAuthState{}, false, nil
	}
	state := internalClientAuthState{caRevision: applied.Annotations[dbcontroller.InternalClientCARevisionAnnotation]}
	for bundle := []byte(applied.Data[postgres.SecretKeyCA]); len(bundle) > 0; {
		var block *pem.Block
		block, bundle = pem.Decode(bundle)
		if block == nil {
			break
		}
		if block.Type != certPEMBlockType || len(block.Headers) != 0 {
			continue
		}
		root, err := x509.ParseCertificate(block.Bytes)
		if err == nil {
			state.cas = append(state.cas, root)
		}
	}
	if len(state.cas) > 0 {
		state.config = pginstance.ClientAuthFromConfigMap(applied)
	}
	return state, true, nil
}

func desiredInternalClientCAs(ctx context.Context, cli client.Client, provider *infraApi.DatabaseProvider, applied internalClientAuthState,
	root *x509.Certificate, revision string,
) []*x509.Certificate {
	cas := []*x509.Certificate{root}
	if len(applied.cas) > 1 && root.Equal(applied.cas[0]) {
		migrated, err := internalClientClaimsUseCA(ctx, cli, provider, root, revision)
		if err != nil {
			log.FromContext(ctx).Error(err, "Checking claim certificates before retiring previous Internal client CAs")
		}
		if migrated {
			return cas
		}
	}
	for _, previous := range applied.cas {
		if !root.Equal(previous) {
			cas = append(cas, previous)
		}
	}
	return cas
}

func encodeClientCAs(cas []*x509.Certificate) []byte {
	var bundle bytes.Buffer
	for _, ca := range cas {
		bundle.Write(pem.EncodeToMemory(&pem.Block{Type: certPEMBlockType, Bytes: ca.Raw}))
	}
	return bundle.Bytes()
}

func internalClientClaimsUseCA(ctx context.Context, cli client.Client, provider *infraApi.DatabaseProvider, root *x509.Certificate, revision string) (bool, error) {
	claims := &infraApi.DatabaseClaimList{}
	if err := cli.List(ctx, claims); err != nil {
		return false, fmt.Errorf("listing database claims: %w", err)
	}
	caPEM := encodeClientCAs([]*x509.Certificate{root})
	for i := range claims.Items {
		claim := &claims.Items[i]
		if claim.Status.Provider != provider.Name || dbcontroller.EffectiveAuthMethod(claim) != infraApi.DatabaseClaimAuthClientCertificate {
			continue
		}
		secret := &corev1.Secret{}
		key := client.ObjectKey{Namespace: claim.Namespace, Name: dbcontroller.SecretNameForDatabaseClaim(claim)}
		if err := cli.Get(ctx, key, secret); err != nil {
			if apierrors.IsNotFound(err) && claim.Status.Connection.SecretRef.Name == "" {
				continue
			}
			return false, client.IgnoreNotFound(err)
		}
		role := dbcontroller.RoleNameForDatabaseClaim(claim)
		if dbcontroller.RejectForeignCredentialsSecret(secret, claim.UID, role) != nil && claim.Status.Connection.SecretRef.Name == "" {
			continue
		}
		certPEM, keyPEM := secret.Data[postgres.SecretKeyTLSCert], secret.Data[postgres.SecretKeyTLSKey]
		if !dbcontroller.CredentialStampMatches(secret, claim.UID, role) || !dbcontroller.ClientCertificateHasCARevision(certPEM, revision) ||
			dbcontroller.ValidateClientCertificatePair(certPEM, keyPEM, role, caPEM) != nil {
			return false, nil
		}
	}
	return true, nil
}

func ensureInternalClientCA(ctx context.Context, cli client.Client, key client.ObjectKey, provider *infraApi.DatabaseProvider, trustEstablished bool) (*corev1.Secret, error) {
	ca := &corev1.Secret{}
	err := cli.Get(ctx, key, ca)
	if !apierrors.IsNotFound(err) || trustEstablished {
		return ca, err
	}

	ca, err = newInternalClientCA(key, time.Now())
	if err != nil {
		return nil, fmt.Errorf("generating Internal client CA: %w", err)
	}
	if err := controllerutil.SetControllerReference(provider, ca, cli.Scheme()); err != nil {
		return nil, fmt.Errorf("setting Internal client CA owner: %w", err)
	}
	if err := cli.Create(ctx, ca); apierrors.IsAlreadyExists(err) {
		return ca, cli.Get(ctx, key, ca)
	} else if err != nil {
		return nil, fmt.Errorf("creating Internal client CA signing Secret: %w", err)
	}
	return ca, nil
}

func newInternalClientCA(key client.ObjectKey, now time.Time) (*corev1.Secret, error) {
	signingKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	// Keep the signing root stable across reconcile, restart, and leaf renewal.
	root := &x509.Certificate{
		SerialNumber:          serial.Add(serial, big.NewInt(1)),
		Subject:               pkix.Name{CommonName: key.Name},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.AddDate(10, 0, 0),
		IsCA:                  true,
		BasicConstraintsValid: true,
		MaxPathLenZero:        true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	certificate, err := x509.CreateCertificate(rand.Reader, root, root, &signingKey.PublicKey, signingKey)
	if err != nil {
		return nil, err
	}
	privateKey, err := x509.MarshalPKCS8PrivateKey(signingKey)
	if err != nil {
		return nil, err
	}
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: key.Namespace,
			Name:      key.Name,
			Labels:    map[string]string{labels.ManagedBy: labels.ManagedByValue},
		},
		Type: corev1.SecretTypeTLS,
		Data: map[string][]byte{
			corev1.TLSCertKey:       pem.EncodeToMemory(&pem.Block{Type: certPEMBlockType, Bytes: certificate}),
			corev1.TLSPrivateKeyKey: pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateKey}),
		},
	}, nil
}

func validateInternalClientCA(secret *corev1.Secret, now time.Time) (*x509.Certificate, error) {
	pair, err := tls.X509KeyPair(secret.Data[corev1.TLSCertKey], secret.Data[corev1.TLSPrivateKeyKey])
	if err != nil || len(pair.Certificate) != 1 {
		return nil, errors.New("expected a single CA certificate and matching private key")
	}
	root, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil || !root.IsCA || root.KeyUsage&x509.KeyUsageCertSign == 0 || root.CheckSignatureFrom(root) != nil {
		return nil, errors.New("expected a self-signed CA certificate with signing usage")
	}
	if !clientCAValidAt(root, now) {
		return nil, errors.New("CA certificate is outside its validity period")
	}
	return root, nil
}

func clientCAValidAt(ca *x509.Certificate, now time.Time) bool {
	return !now.Before(ca.NotBefore) && now.Before(ca.NotAfter)
}

func desiredClientCAIssuer(key client.ObjectKey, secretName string) *unstructured.Unstructured {
	issuer := &unstructured.Unstructured{Object: map[string]any{
		"spec": map[string]any{"ca": map[string]any{"secretName": secretName}},
	}}
	issuer.SetGroupVersionKind(gvk.CertManagerIssuer)
	issuer.SetNamespace(key.Namespace)
	issuer.SetName(key.Name)
	return issuer
}

func clientCAIssuerReady(issuer *unstructured.Unstructured, secretName string, provider *infraApi.DatabaseProvider) bool {
	configuredSecret, _, _ := unstructured.NestedString(issuer.Object, "spec", "ca", "secretName")
	if configuredSecret != secretName || !metav1.IsControlledBy(issuer, provider) {
		return false
	}
	values, _, _ := unstructured.NestedSlice(issuer.Object, "status", "conditions")
	for _, value := range values {
		if cond, ok := value.(map[string]any); ok && cond["type"] == "Ready" && cond["status"] == "True" {
			return true
		}
	}
	return false
}

func (m *Controller) internalClientAuthReadinessAction(ctx context.Context, rr *odhtypes.ReconciliationRequest) error {
	provider := rr.Instance.(*infraApi.DatabaseProvider)
	if provider.Spec.Internal == nil || provider.Spec.Internal.ClientAuth == nil {
		rr.Conditions.ClearCondition(dbcontroller.ConditionClientAuthReady)
		rr.Conditions.ClearCondition(dbcontroller.ConditionClientCertificateIssuanceReady)
		return nil
	}
	versionCheck, _ := rr.Extensions[internalServerVersionKey].(internalServerVersionCheck)
	version := versionCheck.version
	versionKnown := version.Major > 0
	if versionKnown && version.Major < postgres.ClientCertificateGroupMinMajor {
		unsupported := claimerrors.ClientCertificatePostgresVersionUnsupported{
			Version: version.String(), Minimum: postgres.ClientCertificateGroupMinMajor,
		}
		for _, conditionType := range []fwapi.ConditionType{
			dbcontroller.ConditionClientAuthReady,
			dbcontroller.ConditionClientCertificateIssuanceReady,
		} {
			rr.Conditions.MarkFalse(conditionType,
				conditions.WithObservedGeneration(provider.Generation),
				conditions.WithReason(dbcontroller.ReasonClientCertificatePostgresVersionUnsupported),
				conditions.WithMessage(unsupported.Error()))
		}
		return nil
	}
	versionMessage := clientAuthVersionPending
	if versionCheck.readErr != nil {
		versionMessage = versionCheck.readErr.Error()
	}
	state, configured := rr.Extensions[clientAuthStateKey].(internalClientAuthState)
	switch {
	case !configured:
		// Without cert-manager's API, only the already deployed configuration backs logins.
		var err error
		state, _, err = loadAppliedClientAuth(ctx, rr.Client, provider, dbcontroller.OperatorNamespace(m.cfg))
		if err != nil {
			return err
		}
	case state.blocker != "":
		markClientCertificateIssuancePending(rr, state.blocker)
	case !versionKnown:
		markClientCertificateIssuancePending(rr, versionMessage)
	default:
		rr.Conditions.MarkTrue(dbcontroller.ConditionClientCertificateIssuanceReady,
			conditions.WithObservedGeneration(provider.Generation),
			conditions.WithReason("ClientCertificateIssuerReady"),
			conditions.WithMessagef("The client CA Issuer is ready. The client CA expires on %s", state.cas[0].NotAfter.Format(time.DateOnly)))
	}
	if state.config.ConfigHash == "" {
		markClientAuthPending(rr, "PostgreSQL client logins require usable public client CA trust")
		return nil
	}
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Namespace: dbcontroller.InternalNamespace(provider, m.cfg.OperatorNamespace), Name: dbcontroller.InternalServiceName(provider.Name)}
	if err := rr.Client.Get(ctx, key, sts); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("reading StatefulSet for Internal client authentication: %w", err)
	}
	if !pginstance.ClientAuthRolloutReady(sts, state.config.ConfigHash) || !dbcontroller.ProviderReachable(provider.GetConditions()) {
		const message = "Waiting for PostgreSQL to run the current client CA and login rules"
		if state.caRevision != "" {
			rr.Conditions.MarkFalse(dbcontroller.ConditionClientAuthReady,
				conditions.WithObservedGeneration(provider.Generation),
				conditions.WithReason(dbcontroller.ReasonClientCARolloutPending),
				conditions.WithMessage(message))
		} else {
			markClientAuthPending(rr, message)
		}
		return nil
	}
	now := time.Now()
	if !slices.ContainsFunc(state.cas, func(ca *x509.Certificate) bool { return clientCAValidAt(ca, now) }) {
		markClientAuthPending(rr, "The deployed PostgreSQL client CA is outside its validity period")
		return nil
	}
	if !versionKnown {
		rr.Conditions.MarkUnknown(dbcontroller.ConditionClientAuthReady,
			conditions.WithObservedGeneration(provider.Generation),
			conditions.WithReason(dbcontroller.ReasonClientCertificatePostgresVersionUnknown),
			conditions.WithMessage(versionMessage))
		return nil
	}
	rr.Conditions.MarkTrue(dbcontroller.ConditionClientAuthReady,
		conditions.WithObservedGeneration(provider.Generation),
		conditions.WithReason("ClientAuthConfigured"),
		conditions.WithMessage("PostgreSQL is ready for client certificate logins"))
	return nil
}

func markClientAuthPending(rr *odhtypes.ReconciliationRequest, message string) {
	rr.Conditions.MarkFalse(dbcontroller.ConditionClientAuthReady,
		conditions.WithObservedGeneration(rr.Instance.GetGeneration()),
		conditions.WithReason(dbcontroller.ReasonClientAuthNotReady),
		conditions.WithMessage(message))
}

func markClientCertificateIssuancePending(rr *odhtypes.ReconciliationRequest, message string) {
	rr.Conditions.MarkFalse(dbcontroller.ConditionClientCertificateIssuanceReady,
		conditions.WithObservedGeneration(rr.Instance.GetGeneration()),
		conditions.WithReason(dbcontroller.ReasonClientCertificateIssuanceNotReady),
		conditions.WithMessage(message))
}
