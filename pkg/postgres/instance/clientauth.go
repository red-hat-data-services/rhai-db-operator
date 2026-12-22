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

package instance

import (
	"crypto/sha256"
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/opendatahub-io/opendatahub-db-operator/pkg/postgres"
)

const ClientAuthConfigHashAnnotation = "db.infrastructure.opendatahub.io/client-auth-config-hash"
const clientAuthHBAKey = "pg_hba.conf"

// The RHEL PostgreSQL image initializes its own HBA file in PGDATA. Keep its
// local and password rules after the reject rules for certificate-only roles.
const passwordAuthHBA = `host all,replication +` + postgres.ClientCertificateGroup + ` all reject
local all,replication +` + postgres.ClientCertificateGroup + ` reject
include /var/lib/pgsql/data/userdata/pg_hba.conf
`

const clientAuthHBA = `hostssl all +` + postgres.ClientCertificateGroup + ` all cert
` + passwordAuthHBA

func ClientAuthConfig(namespace, name string, publicCA []byte) (*corev1.ConfigMap, ClientAuth) {
	config := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name},
		Data: map[string]string{
			postgres.SecretKeyCA: string(publicCA),
			clientAuthHBAKey:     clientAuthHBA,
		},
	}
	return config, ClientAuthFromConfigMap(config)
}

func ClientAuthFromConfigMap(config *corev1.ConfigMap) ClientAuth {
	ca, hba := config.Data[postgres.SecretKeyCA], config.Data[clientAuthHBAKey]
	if ca == "" || hba == "" {
		return ClientAuth{}
	}
	hash := sha256.Sum256([]byte(hba + ca))
	return ClientAuth{ConfigMapName: config.Name, ConfigHash: fmt.Sprintf("%x", hash)}
}

func ClientAuthRolloutReady(sts *appsv1.StatefulSet, configHash string) bool {
	return configHash != "" && sts.Spec.Template.Annotations[ClientAuthConfigHashAnnotation] == configHash &&
		sts.Status.ObservedGeneration >= sts.Generation && sts.Status.UpdateRevision != "" &&
		sts.Status.CurrentRevision == sts.Status.UpdateRevision &&
		sts.Status.UpdatedReplicas == InternalPostgresReplicaCount &&
		sts.Status.ReadyReplicas == InternalPostgresReplicaCount
}
