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
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	api "github.com/opendatahub-io/odh-platform-utilities/framework/api"
	odherrors "github.com/opendatahub-io/odh-platform-utilities/framework/controller/actions/errors"
	"github.com/opendatahub-io/odh-platform-utilities/framework/controller/conditions"
	odhtypes "github.com/opendatahub-io/odh-platform-utilities/framework/controller/types"
	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	dbcontroller "github.com/opendatahub-io/opendatahub-db-operator/pkg/controller"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/controller/claimerrors"
	dbmetrics "github.com/opendatahub-io/opendatahub-db-operator/pkg/metrics"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/resources/gvk"
)

// providerBindingRequeueAfter is a short pause after persisting status.provider
// so the next reconcile sees a durable binding before Ensure mutates Postgres.
const providerBindingRequeueAfter = time.Second

func (m *Controller) provisionAction(ctx context.Context, rr *odhtypes.ReconciliationRequest) error {
	obj, ok := rr.Instance.(*infraApi.DatabaseClaim)
	if !ok {
		return fmt.Errorf("instance is not a DatabaseClaim")
	}

	provider, err := dbcontroller.ResolveForCurrentOrDefault(ctx, rr.Client, obj.Spec.Provider, obj.Status.Provider)
	if err != nil {
		if notFound, ok := errors.AsType[dbcontroller.ErrNotFound](err); ok {
			dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
				conditions.WithError(notFound),
				conditions.WithReason(dbcontroller.ReasonProviderNotFound))
			rr.Conditions.Mark(ConditionTLSConfiguration, metav1.ConditionUnknown,
				conditions.WithReason(dbcontroller.ReasonProviderNotFound),
				conditions.WithMessage(notFound.Error()))
			return odherrors.NewStopErrorW(err).WithRequeueAfter(m.retryInterval())
		}
		return fmt.Errorf("resolving provider: %w", err)
	}

	// Persist status.provider before any Postgres mutation. The framework
	// applies status only after actions return; if Ensure created a role and
	// the process died before status landed, cleanup would see an empty
	// provider and drop the finalizer without DropRole.
	if obj.Status.Provider != provider.Name {
		obj.Status.Provider = provider.Name
		dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
			conditions.WithReason(dbcontroller.ReasonProviderBound),
			conditions.WithMessage(fmt.Sprintf("bound to DatabaseProvider %q; provisioning on next reconcile", provider.Name)))
		rr.Conditions.Mark(ConditionTLSConfiguration, metav1.ConditionUnknown,
			conditions.WithReason(dbcontroller.ReasonProviderBound),
			conditions.WithMessage(fmt.Sprintf("waiting to provision against DatabaseProvider %q", provider.Name)))
		return odherrors.NewStopErrorW(fmt.Errorf("persisted provider binding %q", provider.Name)).
			WithRequeueAfter(providerBindingRequeueAfter)
	}

	if err := dbcontroller.StopIfUnsupportedClaimExtensions(rr, obj.Spec.Extensions); err != nil {
		return err
	}

	if !dbcontroller.ProviderReachable(provider.GetConditions()) {
		dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
			conditions.WithReason(dbcontroller.ReasonProviderNotReady),
			conditions.WithMessage(fmt.Sprintf("DatabaseProvider %q is not Reachable", provider.Name)))
		rr.Conditions.Mark(ConditionTLSConfiguration, metav1.ConditionUnknown,
			conditions.WithReason(dbcontroller.ReasonProviderNotReady),
			conditions.WithMessage(fmt.Sprintf("waiting for DatabaseProvider %q to become Reachable", provider.Name)))
		return odherrors.NewStopErrorW(fmt.Errorf("provider %q not reachable", provider.Name)).
			WithRequeueAfter(m.retryInterval())
	}

	if dbcontroller.EffectiveAuthMethod(obj) == infraApi.DatabaseClaimAuthClientCertificate {
		// Remove this Internal-only gate when RHAI-138520 wires client-CA
		// issuance and PostgreSQL certificate logins. Until then, refuse
		// before opening Postgres so we never request a Certificate or
		// publish verify-full credentials the server would reject.
		if provider.Spec.Type == infraApi.ProviderTypeInternal {
			return m.stopClientCertificate(rr, claimerrors.ClientCertificateNotSupported{
				Provider: provider.Name,
				Detail:   "Internal PostgreSQL does not accept certificate logins yet",
			})
		}
		if err := dbcontroller.RequireCertManagerForClientCertificates(ctx, rr.Client); err != nil {
			return m.stopClientCertificate(rr, err)
		}
	}

	pgClient, resolvedCfg, err := dbcontroller.NewClient(
		ctx,
		rr.Client,
		provider,
		m.cfg,
		m.PostgresClientFactory,
	)
	if err != nil {
		dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
			conditions.WithError(err))
		rr.Conditions.Mark(ConditionTLSConfiguration, metav1.ConditionUnknown,
			conditions.WithReason(dbcontroller.ReasonTLSProvisioning),
			conditions.WithMessage(err.Error()))
		if retryErr := dbcontroller.StopWithQuickRetryIfConnectionRefused(err); retryErr != nil {
			return retryErr
		}
		return odherrors.NewStopErrorW(err).WithRequeueAfter(m.retryInterval())
	}
	defer pgClient.Close()

	markTLS(rr, pgClient.Config())

	provisioner := DatabaseProvisioner{
		Client:            rr.Client,
		Claim:             obj,
		Provider:          provider,
		Postgres:          pgClient,
		ProviderConfig:    resolvedCfg,
		ClientFactory:     m.PostgresClientFactory,
		OperatorNamespace: dbcontroller.OperatorNamespace(m.cfg),
	}
	secret, err := provisioner.Ensure(ctx)
	if notFound, ok := errors.AsType[claimerrors.DatabaseNotFound](err); ok {
		dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
			conditions.WithReason(dbcontroller.ReasonDatabaseNotFound),
			conditions.WithMessage(fmt.Sprintf("database %q does not exist on provider %q", notFound.Database, provider.Name)))
		return odherrors.NewStopErrorW(notFound).WithRequeueAfter(m.retryInterval())
	}
	if denied, ok := errors.AsType[claimerrors.DatabaseCreateNotAllowed](err); ok {
		dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
			conditions.WithReason(dbcontroller.ReasonDatabaseCreateNotAllowed),
			conditions.WithMessage(denied.Error()))
		// Terminal policy denial: do not polite-requeue; wait for a claim/provider change.
		return odherrors.NewStopErrorW(denied)
	}
	if secretNotOwned, ok := errors.AsType[claimerrors.SecretNotOwned](err); ok {
		dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
			conditions.WithReason(dbcontroller.ReasonSecretNotOwned),
			conditions.WithMessage(secretNotOwned.Error()))
		// Terminal policy denial: no polite requeue. Recovery happens on
		// the next periodic reconcile once the colliding Secret is removed —
		// the Owns(Secret) watch maps deletions to the Secret's controller
		// owner, not to this claim.
		return odherrors.NewStopErrorW(secretNotOwned)
	}
	if missingExt, ok := errors.AsType[claimerrors.ExtensionNotAvailable](err); ok {
		dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
			conditions.WithReason(dbcontroller.ReasonExtensionNotAvailable),
			conditions.WithMessage(missingExt.Error()))
		// Out-of-band install in the target DB; requeue like DatabaseNotFound.
		return odherrors.NewStopErrorW(missingExt).WithRequeueAfter(m.retryInterval())
	}
	if certErr := m.finishClientCertificateProvision(rr, obj, provider, err); certErr != nil {
		return certErr
	}
	if err != nil {
		dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
			conditions.WithError(err))
		return err
	}

	// The controller ownerRef routes Owns(Secret) drift events to this claim
	// and lets GC collect the Secret after claim deletion. Foreign Secrets
	// colliding on the name are rejected earlier in the provisioner, via
	// RejectForeignCredentialsSecret.
	if err := controllerutil.SetControllerReference(obj, secret, rr.Client.Scheme()); err != nil {
		return fmt.Errorf("setting credentials Secret owner reference: %w", err)
	}
	if err := rr.AddResources(secret); err != nil {
		return fmt.Errorf("adding credentials Secret to resources: %w", err)
	}

	connection := provisioner.ConnectionStatus()
	obj.Status.Database = connection.Database
	obj.Status.Connection = connection
	dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionTrue,
		conditions.WithReason(dbcontroller.ReasonUserProvisioned),
		conditions.WithMessage(fmt.Sprintf("User provisioned on database %q (provider %q)", connection.Database, provider.Name)))
	markTLS(rr, pgClient.Config())

	return nil
}

func markTLS(rr *odhtypes.ReconciliationRequest, cfg postgres.Config) {
	switch {
	case !cfg.TLSEnabled():
		rr.Conditions.Mark(ConditionTLSConfiguration, metav1.ConditionFalse,
			conditions.WithSeverity(api.ConditionSeverityInfo),
			conditions.WithReason(dbcontroller.ReasonTLSNotEnabled),
			conditions.WithMessage("TLS is not enabled"))
	case cfg.TLSReady():
		rr.Conditions.Mark(ConditionTLSConfiguration, metav1.ConditionTrue,
			conditions.WithReason(dbcontroller.ReasonTLSConfigured),
			conditions.WithMessage("TLS configuration is ready"))
	default:
		rr.Conditions.Mark(ConditionTLSConfiguration, metav1.ConditionFalse,
			conditions.WithReason(dbcontroller.ReasonTLSProvisioning),
			conditions.WithMessage("TLS configuration is pending"))
	}
}

func (m *Controller) cleanupAction(ctx context.Context, rr *odhtypes.ReconciliationRequest) error {
	obj, ok := rr.Instance.(*infraApi.DatabaseClaim)
	if !ok {
		return fmt.Errorf("instance is not a DatabaseClaim")
	}

	// Drop the series as soon as cleanup starts so metrics follow claim
	// deletion even when DatabaseService is absent and cannot prune.
	dbmetrics.DeleteClaimProvisioned(infraApi.DatabaseClaimKind, obj.Namespace, obj.Name)

	role := dbcontroller.RoleNameForDatabaseClaim(obj)

	// Never drop the finalizer while cleanup fails. A timed grace release would
	// leave an enabled LOGIN role (and password) behind if PostgreSQL is down
	// or ownership cleanup keeps erroring. Keep returning errors so reconcile
	// retries until the role is gone. DropRole/DropDatabase terminate leftover
	// claim sessions (or FORCE the database drop) so open app connections do
	// not stick the finalizer.
	//
	// Cleanup must stay on the provider this claim bound to. Never re-resolve
	// via selector: a rebound provider could DropDatabase on the wrong backend
	// when DeletionPolicy=Delete.
	//
	// Owns(Secret) is deferred, so deploy may not rely on GC alone. Always
	// delete the credentials Secret once Postgres cleanup is done or skipped.
	if obj.Status.Provider == "" {
		return m.finishClaimCleanup(ctx, rr.Client, obj, nil)
	}
	provider, err := dbcontroller.ResolveForCurrent(
		ctx,
		rr.Client,
		infraApi.ProviderRef{Name: obj.Status.Provider},
		"",
	)
	if err != nil {
		if _, ok := errors.AsType[dbcontroller.ErrNotFound](err); ok {
			return m.finishClaimCleanup(ctx, rr.Client, obj, nil)
		}
		return err
	}

	pgClient, providerCfg, err := dbcontroller.NewClient(
		ctx,
		rr.Client,
		provider,
		m.cfg,
		m.PostgresClientFactory,
	)
	if err != nil {
		// Do not return StopError here: that would allow finalizer removal
		// before cleanup finishes.
		return fmt.Errorf("opening postgres client for provider %q: %w", provider.Name, err)
	}
	defer pgClient.Close()

	database := obj.Status.Database
	if database == "" {
		database = dbcontroller.ResolveDatabase(obj.Spec.Database, providerCfg)
	}

	roleExists, err := postgres.RoleExists(ctx, pgClient, role)
	if err != nil {
		return fmt.Errorf("checking role %q existence: %w", role, err)
	}
	if roleExists {
		if err := dbcontroller.ClearRoleOwnershipInDatabase(
			ctx,
			pgClient,
			providerCfg,
			m.PostgresClientFactory,
			database,
			role,
		); err != nil {
			return fmt.Errorf("clearing owned objects for role %q in database %q: %w", role, database, err)
		}
		if err := postgres.RevokeDatabasePrivileges(ctx, pgClient, database, role); err != nil {
			return fmt.Errorf("revoking privileges from role %q on database %q: %w", role, database, err)
		}
		if err := postgres.DropRole(ctx, pgClient, role); err != nil {
			return fmt.Errorf("dropping role %q: %w", role, err)
		}
	}

	others, err := dbcontroller.ListDatabaseClaims(ctx, rr.Client)
	if err != nil {
		return fmt.Errorf("listing DatabaseClaims before database drop: %w", err)
	}

	// Skip SchemaClaim listing when we would not drop anyway (e.g. Retain).
	if !dbcontroller.ShouldDropClaimDatabase(obj, providerCfg.DBName, others, nil) {
		return m.finishClaimCleanup(ctx, rr.Client, obj, provider)
	}
	schemaClaims, err := dbcontroller.ListSchemaClaims(ctx, rr.Client)
	if err != nil {
		if !schemaClaimAPIUnavailable(err) {
			return fmt.Errorf("listing SchemaClaims before database drop: %w", err)
		}
		// SchemaClaim CRD/API absent: nothing to protect.
	} else if !dbcontroller.ShouldDropClaimDatabase(obj, providerCfg.DBName, others, schemaClaims) {
		return m.finishClaimCleanup(ctx, rr.Client, obj, provider)
	}
	if err := postgres.DropDatabase(ctx, pgClient, database); err != nil {
		return fmt.Errorf("dropping database %q: %w", database, err)
	}
	return m.finishClaimCleanup(ctx, rr.Client, obj, provider)
}

func (m *Controller) finishClientCertificateProvision(
	rr *odhtypes.ReconciliationRequest,
	obj *infraApi.DatabaseClaim,
	provider *infraApi.DatabaseProvider,
	ensureErr error,
) error {
	if dbcontroller.EffectiveAuthMethod(obj) != infraApi.DatabaseClaimAuthClientCertificate {
		return nil
	}
	reason, apply, terminal := clientCertificateOutcome(ensureErr)
	if apply {
		if err := m.addClientCertificate(rr, obj, provider); err != nil {
			return err
		}
	}
	return m.stopClientCertificateOutcome(rr, ensureErr, reason, apply, terminal)
}

func (m *Controller) addClientCertificate(
	rr *odhtypes.ReconciliationRequest,
	obj *infraApi.DatabaseClaim,
	provider *infraApi.DatabaseProvider,
) error {
	issuer, err := dbcontroller.ResolveClientCertificateIssuer(provider, dbcontroller.OperatorNamespace(m.cfg))
	if err != nil {
		return nil
	}
	cert := dbcontroller.DesiredClientCertificate(obj, issuer)
	if cert == nil {
		return nil
	}
	if err := rr.AddResources(cert); err != nil {
		return fmt.Errorf("adding client Certificate to resources: %w", err)
	}
	return nil
}

func (m *Controller) stopClientCertificate(rr *odhtypes.ReconciliationRequest, err error) error {
	reason, apply, terminal := clientCertificateOutcome(err)
	// Unclassified errors (e.g. Forbidden while checking CRDs) must not be
	// dropped: finishClientCertificateProvision falls through to the generic
	// handler, but this gate wrapper is the only return path.
	if err != nil && reason == "" {
		dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
			conditions.WithError(err))
		return err
	}
	return m.stopClientCertificateOutcome(rr, err, reason, apply, terminal)
}

func (m *Controller) stopClientCertificateOutcome(
	rr *odhtypes.ReconciliationRequest,
	err error,
	reason string,
	apply, terminal bool,
) error {
	if reason == "" {
		return nil
	}
	dbcontroller.MarkClaimProvisioned(rr, metav1.ConditionFalse,
		conditions.WithReason(reason),
		conditions.WithMessage(err.Error()))
	if terminal {
		return odherrors.NewStopErrorW(err)
	}
	if apply {
		// StopError would skip deploy; the Certificate must still be applied.
		return odherrors.NewRequeueAfterError(m.retryInterval())
	}
	return odherrors.NewStopErrorW(err).WithRequeueAfter(m.retryInterval())
}

func clientCertificateOutcome(err error) (reason string, apply, terminal bool) {
	if err == nil {
		return "", true, false
	}
	if _, ok := errors.AsType[claimerrors.ClientCertificateNotSupported](err); ok {
		return dbcontroller.ReasonClientCertificateNotSupported, false, true
	}
	if _, ok := errors.AsType[claimerrors.ClientCertificatePostgresVersionUnsupported](err); ok {
		// Requeue without issuing a certificate. An upgraded server can satisfy
		// the version floor on a later reconcile; the claim spec does not change.
		return dbcontroller.ReasonClientCertificatePostgresVersionUnsupported, false, false
	}
	if _, ok := errors.AsType[claimerrors.ClientCertificateTLSNotReady](err); ok {
		return dbcontroller.ReasonClientCertificateTLSNotReady, true, false
	}
	if _, ok := errors.AsType[claimerrors.ClientCertificateServerTrustInvalid](err); ok {
		return dbcontroller.ReasonClientCertificateServerTrustInvalid, true, false
	}
	if _, ok := errors.AsType[claimerrors.IssuerNotFound](err); ok {
		return dbcontroller.ReasonIssuerNotFound, true, false
	}
	if _, ok := errors.AsType[claimerrors.CertificateNotReady](err); ok {
		return dbcontroller.ReasonCertificateNotReady, true, false
	}
	if _, ok := errors.AsType[claimerrors.CertificateInvalid](err); ok {
		return dbcontroller.ReasonCertificateInvalid, true, false
	}
	if _, ok := errors.AsType[claimerrors.CertManagerUnavailable](err); ok {
		return dbcontroller.ReasonCertManagerUnavailable, false, false
	}
	return "", false, false
}

func (m *Controller) finishClaimCleanup(
	ctx context.Context,
	cli client.Client,
	claim *infraApi.DatabaseClaim,
	provider *infraApi.DatabaseProvider,
) error {
	if err := deleteClientCertificate(ctx, cli, claim, provider, dbcontroller.OperatorNamespace(m.cfg)); err != nil {
		return err
	}
	return deleteClaimCredentialsSecret(ctx, cli, claim)
}

func deleteClientCertificate(
	ctx context.Context,
	cli client.Client,
	claim *infraApi.DatabaseClaim,
	provider *infraApi.DatabaseProvider,
	operatorNamespace string,
) error {
	if dbcontroller.EffectiveAuthMethod(claim) != infraApi.DatabaseClaimAuthClientCertificate {
		return nil
	}
	// Issuance location does not depend on the current clientAuth/TLS opt-in.
	// Internal Certificates live in InternalNamespace; External in the operator
	// namespace. Resolve would fail after clientAuth is removed and leak the
	// Certificate in the provider namespace.
	ns := operatorNamespace
	if provider != nil && provider.Spec.Type == infraApi.ProviderTypeInternal {
		ns = dbcontroller.InternalNamespace(provider, operatorNamespace)
	}
	if ns == "" || claim.UID == "" {
		return nil
	}
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(gvk.CertManagerCertificate)
	obj.SetName(dbcontroller.ClientCertificateName(claim.UID))
	obj.SetNamespace(ns)
	if err := cli.Delete(ctx, obj); client.IgnoreNotFound(err) != nil {
		if meta.IsNoMatchError(err) {
			return deleteIssuanceSecret(ctx, cli, ns, obj.GetName())
		}
		return fmt.Errorf("deleting client Certificate %s/%s: %w", ns, obj.GetName(), err)
	}
	// cert-manager's default --enable-certificate-owner-ref=false leaves the
	// issuance Secret after the Certificate is deleted.
	return deleteIssuanceSecret(ctx, cli, ns, obj.GetName())
}

func deleteIssuanceSecret(ctx context.Context, cli client.Client, namespace, name string) error {
	secret := &corev1.Secret{}
	secret.Name = name
	secret.Namespace = namespace
	if err := cli.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting issuance Secret %s/%s: %w", namespace, name, err)
	}
	return nil
}

func deleteClaimCredentialsSecret(ctx context.Context, cli client.Client, claim *infraApi.DatabaseClaim) error {
	key := client.ObjectKey{
		Name:      dbcontroller.SecretNameForDatabaseClaim(claim),
		Namespace: claim.Namespace,
	}
	secret := &corev1.Secret{}
	if err := cli.Get(ctx, key, secret); err != nil {
		return client.IgnoreNotFound(err)
	}

	// Name alone is not enough: SchemaClaim "foo" and DatabaseClaim "sc-foo"
	// both default to Secret "sc-foo". Delete only when this claim owns the
	// Secret, or — when the ownerRef was stripped — when the credential stamp
	// still proves the content is this claim's. RejectForeignCredentialsSecret
	// shares the ownership rule with provisioning, so a Secret owned by
	// another controller is never deleted here, forged stamp or not.
	role := dbcontroller.RoleNameForDatabaseClaim(claim)
	if dbcontroller.RejectForeignCredentialsSecret(secret, claim.UID, role) != nil {
		return nil
	}

	if err := cli.Delete(ctx, secret); client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("deleting credentials Secret %s/%s: %w", key.Namespace, key.Name, err)
	}
	return nil
}

func schemaClaimAPIUnavailable(err error) bool {
	return meta.IsNoMatchError(err) || apierrors.IsNotFound(err)
}
