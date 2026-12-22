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

// Operand manifest render harness for manifest linting.
//
// The Internal PostgreSQL backend manifests under
// assets/manifests/internal are Go text templates the operator executes at
// runtime through pkg/postgres/instance.Resources; they cannot be linted as
// YAML directly. This harness renders them through the same renderer with
// representative values so the lint profiles see the object shapes the
// operator applies.
//
// Usage: go run ./test/manifest-lint/render <profile>
//
//	tls   — TLS enabled with a cert-manager-managed issuer and client-auth
//	         config present (ClientCertificate claims in use)
//	notls — TLS not configured (the sslmode disable path)
//
// Values mirror pkg/postgres/instance/resources_test.go and operator
// defaults: the well-known rhai-db provider name, the odh-db-operator-system
// namespace, the compiled default PostgreSQL image (tag-less), and the fixed
// UID/GID 26. They are documented assumptions for template-shape validation,
// not a live DatabaseProvider; runtime values come from the provider spec.
package main

import (
	"context"
	"fmt"
	"os"

	infraApi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres/instance"

	"sigs.k8s.io/yaml"
)

func render(profile string) error {
	base := instance.Data{
		Namespace:          "odh-db-operator-system",
		ProviderName:       "rhai-db",
		ServiceAccountName: "rhai-db-postgres",
		Service:            instance.Service{Name: "rhai-db"},
		PVC:                instance.PVC{Name: "rhai-db", Size: "1Gi"},
		InitDB:             instance.InitDB{ConfigMapName: "rhai-db-initdb", Extensions: []string{"vector"}},
		Postgres: instance.Postgres{
			Image:           "registry.redhat.io/rhel9/postgresql-16",
			Replicas:        1,
			AdminSecretName: "rhai-db-admin",
			DefaultDatabase: "application",
			InstanceHash:    "c0ffee01",
		},
		Network: instance.NetworkPolicy{
			OperatorNamespace: "odh-db-operator-system",
			AllowedNamespaces: []string{"application-a"},
		},
	}

	switch profile {
	case "tls":
		base.TLS = instance.TLS{
			Enabled:           true,
			UsesManagedIssuer: true,
			SecretName:        "rhai-db-tls",
			SecretHash:        "deadbeef",
			IssuerName:        "rhai-db-issuer",
			IssuerRef:         &infraApi.CertManagerIssuerRef{Name: "rhai-db-issuer"},
			Certificate:       instance.Certificate{Name: "rhai-db-certificate"},
		}
		base.ClientAuth = instance.ClientAuth{ConfigMapName: "rhai-db-client-auth", ConfigHash: "abcd1234"}
	case "notls":
		// TLS fields stay zero-valued: the templates take the password-auth
		// branches and omit the Issuer/Certificate objects.
	default:
		return fmt.Errorf("unknown operand profile %q: expected tls or notls", profile)
	}

	objects, err := instance.Resources(context.Background(), base)
	if err != nil {
		return fmt.Errorf("rendering operand profile %q: %w", profile, err)
	}
	for i := range objects {
		out, err := yaml.Marshal(objects[i].Object)
		if err != nil {
			return fmt.Errorf("marshaling rendered object %s: %w", objects[i].GetName(), err)
		}
		if _, err := fmt.Println("---"); err != nil {
			return err
		}
		if _, err := os.Stdout.Write(out); err != nil {
			return err
		}
	}
	fmt.Fprintf(os.Stderr, "rendered %d objects for profile %q\n", len(objects), profile)
	return nil
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: render <tls|notls>")
		os.Exit(2)
	}
	if err := render(os.Args[1]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
