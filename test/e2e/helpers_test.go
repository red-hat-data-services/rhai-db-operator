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

package e2e

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infraapi "github.com/opendatahub-io/opendatahub-db-operator/api/infrastructure/v1alpha1"
	servicesv1alpha1 "github.com/opendatahub-io/opendatahub-db-operator/api/services/v1alpha1"
)

const (
	certManagerProfilePresent = "present"
	certManagerProfileAbsent  = "absent"
)

const connectionScript = `
set -eu
escape_conninfo() {
    printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e "s/'/\\\\'/g"
}
connection="host='$(escape_conninfo "$DB_HOST")'"
connection="$connection port='$(escape_conninfo "$DB_PORT")'"
connection="$connection user='$(escape_conninfo "$DB_USER")'"
connection="$connection password='$(escape_conninfo "$DB_PASSWORD")'"
connection="$connection dbname='$(escape_conninfo "$DB_NAME")'"
connection="$connection sslmode='$(escape_conninfo "$DB_SSLMODE")'"
`

const adminTableSetupScript = connectionScript + `
case "$DB_SSLMODE" in
    verify-full|verify-ca)
        connection="$connection sslrootcert='/etc/db-trust/ca.crt'"
        ;;
    prefer|allow|require)
        if [ -f /etc/db-trust/ca.crt ]; then
            connection="$connection sslrootcert='/etc/db-trust/ca.crt'"
        fi
        ;;
    disable)
        ;;
    *)
        echo "unexpected sslmode: $DB_SSLMODE" >&2
        exit 1
        ;;
esac
psql -X -qAt -v ON_ERROR_STOP=1 -v claim_role="$CLAIM_ROLE" "$connection" <<'SQL'
DROP TABLE IF EXISTS public.claim_contract_test;
CREATE TABLE public.claim_contract_test (value integer);
GRANT SELECT, INSERT ON TABLE public.claim_contract_test TO :"claim_role";
SQL
`

const consumerScript = connectionScript + `
case "$DB_SSLMODE" in
    verify-full)
        connection="$connection sslrootcert='/etc/db-trust/ca.crt'"
        expected='t|42'
        ;;
    disable)
        expected='f|42'
        ;;
    *)
        echo "unexpected sslmode: $DB_SSLMODE" >&2
        exit 1
        ;;
esac
query='INSERT INTO public.claim_contract_test VALUES (42);'
query="$query SELECT ssl, (SELECT value FROM public.claim_contract_test WHERE value = 42 LIMIT 1)"
query="$query FROM pg_stat_ssl WHERE pid = pg_backend_pid()"
result=$(psql -X -qAt -v ON_ERROR_STOP=1 "$connection" -c "$query")
test "$result" = "$expected"
`

// certConsumerScript connects with verify-full and a client certificate pair.
// Cert claim Secrets omit password; libpq must not be given one.
const certConsumerScript = `
set -eu
escape_conninfo() {
    printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e "s/'/\\\\'/g"
}
connection="host='$(escape_conninfo "$DB_HOST")'"
connection="$connection port='$(escape_conninfo "$DB_PORT")'"
connection="$connection user='$(escape_conninfo "$DB_USER")'"
connection="$connection dbname='$(escape_conninfo "$DB_NAME")'"
connection="$connection sslmode='verify-full'"
connection="$connection sslrootcert='/etc/db-trust/ca.crt'"
connection="$connection sslcert='/etc/db-trust/tls.crt'"
connection="$connection sslkey='/etc/db-trust/tls.key'"
query='INSERT INTO public.claim_contract_test VALUES (42);'
query="$query SELECT current_user, ssl,"
query="$query (SELECT value FROM public.claim_contract_test WHERE value = 42 LIMIT 1)"
query="$query FROM pg_stat_ssl WHERE pid = pg_backend_pid()"
result=$(psql -X -qAt -v ON_ERROR_STOP=1 "$connection" -c "$query")
expected="$(escape_conninfo "$DB_USER")|t|42"
test "$result" = "$expected"
`

// certWrongRoleScript uses one claim's certificate with another claim's user.
// Both users must be odh_client_certificate members so HBA selects cert and a
// CN mismatch yields "certificate authentication failed".
const certWrongRoleScript = `
set -eu
escape_conninfo() {
    printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e "s/'/\\\\'/g"
}
connection="host='$(escape_conninfo "$DB_HOST")'"
connection="$connection port='$(escape_conninfo "$DB_PORT")'"
connection="$connection user='$(escape_conninfo "$DB_USER")'"
connection="$connection dbname='$(escape_conninfo "$DB_NAME")'"
connection="$connection sslmode='verify-full'"
connection="$connection sslrootcert='/etc/db-trust/ca.crt'"
connection="$connection sslcert='/etc/db-trust/tls.crt'"
connection="$connection sslkey='/etc/db-trust/tls.key'"
set +e
err=$(psql -X -qAt -v ON_ERROR_STOP=1 "$connection" -c 'SELECT 1' 2>&1)
status=$?
set -e
test "$status" -ne 0
printf '%s\n' "$err" | grep -qi 'certificate authentication failed'
`

func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}

	return fallback
}

func runConsumer(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	restCfg *rest.Config,
	namespace, secretName, image string,
	withCA bool,
) {
	t.Helper()
	runPod(t, ctx, cli, restCfg, consumerPod(namespace, secretName, image, withCA))
}

func runCertConsumer(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	restCfg *rest.Config,
	namespace, secretName, image string,
) {
	t.Helper()
	runPod(t, ctx, cli, restCfg, certConsumerPod(namespace, secretName, image, certConsumerScript))
}

// runCertWrongRoleConsumer mounts certSecret's tls pair and connects as
// userFromSecret's user. Expects certificate authentication failed.
func runCertWrongRoleConsumer(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	restCfg *rest.Config,
	namespace, certSecret, userFromSecret, image string,
) {
	t.Helper()
	g := NewWithT(t)
	pod := certConsumerPod(namespace, certSecret, image, certWrongRoleScript)
	pod.Name = "wrong-role-consumer"
	userSecret := &corev1.Secret{}
	g.Expect(cli.Get(ctx, client.ObjectKey{Namespace: namespace, Name: userFromSecret}, userSecret)).To(Succeed())
	user := string(userSecret.Data["user"])
	g.Expect(user).NotTo(BeEmpty())
	for i := range pod.Spec.Containers[0].Env {
		if pod.Spec.Containers[0].Env[i].Name == "DB_USER" {
			pod.Spec.Containers[0].Env[i].Value = user
			pod.Spec.Containers[0].Env[i].ValueFrom = nil
		}
	}
	// Script exits 0 only after confirming certificate authentication failed.
	runPod(t, ctx, cli, restCfg, pod)
}

func createAdminContractTable(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	restCfg *rest.Config,
	namespace, secretName, databaseName, claimRole, adminSSLMode, image string,
	withCA bool,
) {
	t.Helper()
	pod := consumerPod(namespace, secretName, image, withCA)
	pod.Name = ""
	pod.GenerateName = "claim-contract-table-"
	pod.Spec.Containers[0].Command = []string{"/bin/sh", "-ec", adminTableSetupScript}
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{
		Name: "CLAIM_ROLE", Value: claimRole,
	})
	for i := range pod.Spec.Containers[0].Env {
		switch pod.Spec.Containers[0].Env[i].Name {
		case "DB_NAME":
			pod.Spec.Containers[0].Env[i].Value = databaseName
			pod.Spec.Containers[0].Env[i].ValueFrom = nil
		case "DB_SSLMODE":
			pod.Spec.Containers[0].Env[i].Value = adminSSLMode
			pod.Spec.Containers[0].Env[i].ValueFrom = nil
		}
	}
	runPod(t, ctx, cli, restCfg, pod)
}

func runPod(
	t *testing.T,
	ctx context.Context,
	cli client.Client,
	restCfg *rest.Config,
	pod *corev1.Pod,
) {
	t.Helper()
	g := NewWithT(t)
	g.Expect(cli.Create(ctx, pod)).To(Succeed())
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 30*time.Second)
		defer done()
		if err := cli.Delete(cleanupCtx, pod); err != nil && !apierrors.IsNotFound(err) {
			t.Errorf("cleaning pod %s/%s: %v", pod.Namespace, pod.Name, err)
		}
	})

	err := wait.PollUntilContextTimeout(ctx, 2*time.Second, 3*time.Minute, true, func(ctx context.Context) (bool, error) {
		current := &corev1.Pod{}
		if err := cli.Get(ctx, client.ObjectKeyFromObject(pod), current); err != nil {
			return false, err
		}
		switch current.Status.Phase {
		case corev1.PodSucceeded:
			return true, nil
		case corev1.PodFailed:
			return false, fmt.Errorf("pod failed: %v", current.Status.ContainerStatuses)
		default:
			return false, nil
		}
	})
	if err != nil {
		logCtx, logDone := context.WithTimeout(context.Background(), 15*time.Second)
		defer logDone()
		logs, logErr := consumerLogs(logCtx, restCfg, pod.Namespace, pod.Name)
		if logErr != nil {
			t.Fatalf("waiting for pod %s/%s: %v; reading logs: %v", pod.Namespace, pod.Name, err, logErr)
		}
		t.Fatalf("waiting for pod %s/%s: %v; logs: %s", pod.Namespace, pod.Name, err, logs)
	}
}

const (
	consumerShell    = "/bin/sh"
	shellExitOnError = "-ec"
)

func consumerPod(namespace, secretName, image string, withCA bool) *corev1.Pod {
	secretField := func(envName, key string) corev1.EnvVar {
		return corev1.EnvVar{
			Name: envName,
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName}, Key: key,
			}},
		}
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "connection-consumer", Namespace: namespace},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:    "consumer",
				Image:   image,
				Command: []string{consumerShell, shellExitOnError, consumerScript},
				Env: []corev1.EnvVar{
					secretField("DB_HOST", "host"),
					secretField("DB_PORT", "port"),
					secretField("DB_USER", "user"),
					secretField("DB_PASSWORD", "password"),
					secretField("DB_NAME", "dbname"),
					secretField("DB_SSLMODE", "sslmode"),
				},
			}},
		},
	}
	if withCA {
		pod.Spec.Containers[0].VolumeMounts = []corev1.VolumeMount{{
			Name: "trust", MountPath: "/etc/db-trust", ReadOnly: true,
		}}
		pod.Spec.Volumes = []corev1.Volume{{Name: "trust", VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName: secretName,
				Items:      []corev1.KeyToPath{{Key: "ca.crt", Path: "ca.crt"}},
			},
		}}}
	}
	return pod
}

func certConsumerPod(namespace, secretName, image, script string) *corev1.Pod {
	secretField := func(envName, key string) corev1.EnvVar {
		return corev1.EnvVar{
			Name: envName,
			ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName}, Key: key,
			}},
		}
	}
	keyMode := int32(0o600)
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "cert-connection-consumer", Namespace: namespace},
		Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers: []corev1.Container{{
				Name:    "consumer",
				Image:   image,
				Command: []string{"/bin/sh", "-ec", script},
				Env: []corev1.EnvVar{
					secretField("DB_HOST", "host"),
					secretField("DB_PORT", "port"),
					secretField("DB_USER", "user"),
					secretField("DB_NAME", "dbname"),
				},
				VolumeMounts: []corev1.VolumeMount{{
					Name: "trust", MountPath: "/etc/db-trust", ReadOnly: true,
				}},
			}},
			Volumes: []corev1.Volume{{
				Name: "trust",
				VolumeSource: corev1.VolumeSource{
					Secret: &corev1.SecretVolumeSource{
						SecretName: secretName,
						Items: []corev1.KeyToPath{
							{Key: "ca.crt", Path: "ca.crt"},
							{Key: "tls.crt", Path: "tls.crt"},
							{Key: "tls.key", Path: "tls.key", Mode: &keyMode},
						},
					},
				},
			}},
		},
	}
}

func consumerLogs(ctx context.Context, cfg *rest.Config, namespace, name string) ([]byte, error) {
	cli, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		return nil, err
	}
	return cli.CoreV1().Pods(namespace).GetLogs(name, &corev1.PodLogOptions{}).DoRaw(ctx)
}

// ensureOperandCRDs makes sure the module is enabled so the operand CRDs
// exist. Tests that create providers or claims call it after building their
// client. It is a no-op when the CRDs are already installed; otherwise it
// creates the singleton, waits for the operator to apply and establish the
// CRDs, and removes the singleton at cleanup so later tests observe the
// same starting state. Together with the lifecycle test's conditional
// absence assertions this keeps the e2e package order-independent under
// go test -shuffle=on.
func ensureOperandCRDs(t *testing.T, ctx context.Context, cli client.Client) {
	t.Helper()
	g := NewWithT(t)

	installed := true
	for _, name := range []string{
		infraapi.DatabaseProviderCRDName,
		infraapi.DatabaseClaimCRDName,
		infraapi.SchemaClaimCRDName,
	} {
		err := cli.Get(ctx, client.ObjectKey{Name: name}, &apiextensionsv1.CustomResourceDefinition{})
		if err == nil {
			continue
		}
		g.Expect(apierrors.IsNotFound(err)).To(BeTrue(), "getting operand CRD %s: %v", name, err)
		installed = false
	}
	if installed {
		return
	}

	singleton := &servicesv1alpha1.DatabaseService{
		ObjectMeta: metav1.ObjectMeta{Name: servicesv1alpha1.DatabaseServiceInstanceName},
	}
	g.Expect(cli.Create(ctx, singleton)).To(Succeed(),
		"creating the DatabaseService singleton so the operator installs the operand CRDs")
	t.Cleanup(func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 3*time.Minute)
		defer done()
		err := cli.Delete(cleanupCtx, singleton, client.Preconditions{UID: &singleton.UID})
		if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			t.Errorf("cleaning up the test-enabled DatabaseService singleton: %v", err)
			return
		}
		g.Eventually(func(g Gomega) {
			current := &servicesv1alpha1.DatabaseService{}
			err := cli.Get(cleanupCtx, client.ObjectKey{Name: servicesv1alpha1.DatabaseServiceInstanceName}, current)
			g.Expect(apierrors.IsNotFound(err)).To(BeTrue(),
				"test-enabled singleton still exists after cleanup: %v", err)
		}).WithTimeout(2 * time.Minute).WithPolling(500 * time.Millisecond).Should(Succeed())
	})
	g.Eventually(func(g Gomega) {
		for _, name := range []string{
			infraapi.DatabaseProviderCRDName,
			infraapi.DatabaseClaimCRDName,
			infraapi.SchemaClaimCRDName,
		} {
			crd := &apiextensionsv1.CustomResourceDefinition{}
			g.Expect(cli.Get(ctx, client.ObjectKey{Name: name}, crd)).To(Succeed(),
				"operand CRD %s was not applied by the operator", name)
			established := false
			for _, condition := range crd.Status.Conditions {
				if condition.Type == apiextensionsv1.Established {
					established = condition.Status == apiextensionsv1.ConditionTrue
				}
			}
			g.Expect(established).To(BeTrue(), "operand CRD %s is not Established", name)
		}
	}).WithTimeout(3*time.Minute).WithPolling(2*time.Second).Should(Succeed(),
		"waiting for the operator to install the operand CRDs")
}
