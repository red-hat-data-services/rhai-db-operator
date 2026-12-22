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

package claimerrors

import (
	"fmt"
	"strings"
)

type DatabaseNotFound struct {
	Database string
}

func (e DatabaseNotFound) Error() string {
	return fmt.Sprintf("database %q not found", e.Database)
}

type DatabaseCreateNotAllowed struct {
	Database string
}

func (e DatabaseCreateNotAllowed) Error() string {
	return fmt.Sprintf("creating database %q is not allowed by the provider", e.Database)
}

type SchemaCreateNotAllowed struct {
	Schema string
}

func (e SchemaCreateNotAllowed) Error() string {
	return fmt.Sprintf("creating schema %q is not allowed by the provider", e.Schema)
}

// SchemaReserved is returned when a claim targets a PostgreSQL system or
// default schema that must never be claimed or dropped.
type SchemaReserved struct {
	Schema string
}

func (e SchemaReserved) Error() string {
	return fmt.Sprintf("schema %q is reserved and cannot be claimed", e.Schema)
}

// SchemaNotOwned is returned when the target schema already exists and this
// claim cannot prove it created it (no matching PostgreSQL ownership marker,
// or Status.SchemaCreated does not cover the requested schema). Binding would
// grant the claim role privileges on another tenant's schema.
type SchemaNotOwned struct {
	Schema string
}

func (e SchemaNotOwned) Error() string {
	return fmt.Sprintf("schema %q already exists and was not created by this claim", e.Schema)
}

// SecretNotOwned is returned when the credentials Secret already exists and is
// not controller-owned by this claim (e.g. SchemaClaim "foo" and DatabaseClaim
// "sc-foo" both default to Secret "sc-foo"). Using it would overwrite another
// claim's credentials and rotate its role password.
type SecretNotOwned struct {
	Secret string
}

func (e SecretNotOwned) Error() string {
	return fmt.Sprintf("credentials Secret %q already exists and is not owned by this claim", e.Secret)
}

// ExtensionNotAvailable is returned when a claim requires PostgreSQL
// extensions that are absent from pg_extension in the target database on an
// External provider. The claim must not bind until an administrator installs
// them in that database.
type ExtensionNotAvailable struct {
	Extensions []string
}

func (e ExtensionNotAvailable) Error() string {
	switch len(e.Extensions) {
	case 0:
		return "required extensions are not installed in the target database"
	case 1:
		return fmt.Sprintf("extension %q is not installed in the target database", e.Extensions[0])
	default:
		return fmt.Sprintf(
			"extensions [%s] are not installed in the target database",
			strings.Join(e.Extensions, ", "),
		)
	}
}

// ExtensionNotSupported is returned when a claim names PostgreSQL extensions
// outside the platform SupportedClaimExtensions allow-list.
type ExtensionNotSupported struct {
	Extensions []string
}

func (e ExtensionNotSupported) Error() string {
	switch len(e.Extensions) {
	case 0:
		return "required extensions are not supported"
	case 1:
		return fmt.Sprintf("extension %q is not supported", e.Extensions[0])
	default:
		return fmt.Sprintf(
			"extensions [%s] are not supported",
			strings.Join(e.Extensions, ", "),
		)
	}
}

// ClientCertificateNotSupported is returned when a DatabaseClaim requests
// ClientCertificate authentication but the selected provider is not opted in
// or cannot serve verify-full client certificates.
type ClientCertificateNotSupported struct {
	Provider string
	Detail   string
}

func (e ClientCertificateNotSupported) Error() string {
	if e.Provider == "" {
		if e.Detail == "" {
			return "ClientCertificate authentication is not supported by the selected provider"
		}
		return fmt.Sprintf("ClientCertificate authentication is not supported: %s", e.Detail)
	}
	if e.Detail == "" {
		return fmt.Sprintf("DatabaseProvider %q does not support ClientCertificate authentication", e.Provider)
	}
	return fmt.Sprintf("DatabaseProvider %q does not support ClientCertificate authentication: %s", e.Provider, e.Detail)
}

// ClientCertificatePostgresVersionUnsupported is returned when the server is
// older than the minimum that can grant HBA-only client-certificate group
// membership. Password claims are unaffected.
type ClientCertificatePostgresVersionUnsupported struct {
	Version string
	Minimum int
}

func (e ClientCertificatePostgresVersionUnsupported) Error() string {
	return fmt.Sprintf(
		"ClientCertificate authentication requires PostgreSQL %d or newer; server is %s",
		e.Minimum, e.Version,
	)
}

// ClientCertificateTLSNotReady is returned when the provider is opted in but
// the server trust bundle is not yet usable for sslmode=verify-full.
type ClientCertificateTLSNotReady struct {
	Provider string
}

func (e ClientCertificateTLSNotReady) Error() string {
	if e.Provider == "" {
		return "provider server TLS is not ready for ClientCertificate authentication"
	}
	return fmt.Sprintf("DatabaseProvider %q server TLS is not ready for ClientCertificate authentication", e.Provider)
}

// ClientCertificateServerTrustInvalid is returned when ca.crt is present but
// does not contain a parseable PEM certificate. Error() never includes the
// CA bytes.
type ClientCertificateServerTrustInvalid struct {
	Provider string
}

func (e ClientCertificateServerTrustInvalid) Error() string {
	if e.Provider == "" {
		return "provider server CA is not a parseable PEM certificate"
	}
	return fmt.Sprintf("DatabaseProvider %q server CA is not a parseable PEM certificate", e.Provider)
}

// IssuerNotFound is returned when the cert-manager Issuer resolved from the
// provider does not exist yet.
type IssuerNotFound struct {
	Name      string
	Namespace string
	Kind      string
}

func (e IssuerNotFound) Error() string {
	kind := e.Kind
	if kind == "" {
		kind = "Issuer"
	}
	if e.Namespace == "" {
		return fmt.Sprintf("%s %q not found", kind, e.Name)
	}
	return fmt.Sprintf("%s %q not found in namespace %q", kind, e.Name, e.Namespace)
}

// CertManagerUnavailable is returned when a ClientCertificate claim needs
// cert-manager but its CRDs are not installed.
type CertManagerUnavailable struct{}

func (e CertManagerUnavailable) Error() string {
	return "client certificates require cert-manager, but its CRDs are not installed"
}

// CertificateNotReady is returned when the cert-manager Certificate has not
// produced a usable tls.crt/tls.key pair yet. Detail is empty while issuance
// is still pending; a cert-manager Ready=False / failed attempt is included
// so the claim message names the blocker.
type CertificateNotReady struct {
	Detail string
}

func (e CertificateNotReady) Error() string {
	if e.Detail == "" {
		return "client certificate is not ready"
	}
	return "client certificate is not ready: " + e.Detail
}

// CertificateInvalid is returned when issuance material cannot be published
// (mismatched pair, wrong CN, expired leaf, or leaf not signed by the current
// Issuer CA).
type CertificateInvalid struct {
	Detail string
}

func (e CertificateInvalid) Error() string {
	if e.Detail == "" {
		return "client certificate is invalid"
	}
	return "client certificate is invalid: " + e.Detail
}

// ClientCertificateLoginFailed means the Internal server did not accept the
// candidate connection credentials. Cause comes from the credential-safe client.
type ClientCertificateLoginFailed struct {
	Cause error
}

func (e ClientCertificateLoginFailed) Error() string {
	return fmt.Sprintf("verifying Internal PostgreSQL client certificate login: %s", e.Cause)
}

func (e ClientCertificateLoginFailed) Unwrap() error { return e.Cause }

// PublishedClientCertificateHeld is returned when a new issuance pair cannot be
// published but the already-mounted claim Secret still has a usable
// tls.crt/tls.key pair. Callers keep Provisioned=True, leave that pair in
// place, and surface Cause on the claim so renewal blockers are visible.
type PublishedClientCertificateHeld struct {
	Cause error
}

func (e PublishedClientCertificateHeld) Error() string {
	if e.Cause == nil {
		return "published client certificate held while issuance is blocked"
	}
	return "published client certificate held while issuance is blocked: " + e.Cause.Error()
}

func (e PublishedClientCertificateHeld) Unwrap() error { return e.Cause }
