#!/bin/bash
# Reads manifests/cluster-kube-descheduler-operator.clusterserviceversion.yaml and generates a Kubernetes Deployment.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CSV_FILE="${SCRIPT_DIR}/../manifests/cluster-kube-descheduler-operator.clusterserviceversion.yaml"

if [[ ! -f "${CSV_FILE}" ]]; then
    echo "ERROR: CSV file not found: ${CSV_FILE}" >&2
    exit 1
fi

E2E_OPERATOR_IMAGE=""
if [ -n "${RELEASE_IMAGE_LATEST:-}" ] && [ -n "${NAMESPACE:-}" ]; then
  PREFIX=$(echo "${RELEASE_IMAGE_LATEST}" | cut -d "/" -f1)
  E2E_OPERATOR_IMAGE=$(echo "${PREFIX}/${NAMESPACE}/pipeline:cluster-kube-descheduler-operator")
fi

export OPERATOR_IMAGE="${OPERATOR_IMAGE:-${E2E_OPERATOR_IMAGE:-quay.io/openshift/descheduler-operator:latest}}"
export OPERAND_IMAGE="${OPERAND_IMAGE:-quay.io/openshift/descheduler-operand:latest}"

export TARGET_NS=$(yq '.metadata.namespace' "${CSV_FILE}")
export CL_ROLE_NAME=$(yq '.spec.install.spec.clusterPermissions[0].serviceAccountName' "${CSV_FILE}")
export ROLE_NAME=$(yq '.spec.install.spec.permissions[0].serviceAccountName' "${CSV_FILE}")
export SA_NAME=${CL_ROLE_NAME}

cat <<EOF | yq -P
apiVersion: v1
kind: Namespace
metadata:
  name: ${TARGET_NS}
  labels:
    openshift.io/cluster-monitoring: "true"
    pod-security.kubernetes.io/audit: privileged
    pod-security.kubernetes.io/audit-version: latest
    pod-security.kubernetes.io/enforce: privileged
    pod-security.kubernetes.io/enforce-version: latest
    pod-security.kubernetes.io/warn: privileged
    pod-security.kubernetes.io/warn-version: latest
    security.openshift.io/scc.podSecurityLabelSync: "true"
EOF

echo "---"

yq '(.spec.install.spec.clusterPermissions[0]) as $d | {
  "apiVersion": "rbac.authorization.k8s.io/v1",
  "kind": "ClusterRole",
  "metadata": {
    "name": $d.serviceAccountName
  },
  "rules": $d.rules
}' "${CSV_FILE}"

echo "---"

yq '(.spec.install.spec.permissions[0]) as $d | {
  "apiVersion": "rbac.authorization.k8s.io/v1",
  "kind": "Role",
  "metadata": {
    "name": $d.serviceAccountName,
    "namespace": strenv(TARGET_NS)
  },
  "rules": $d.rules
}' "${CSV_FILE}"

echo "---"

yq '(.spec.install.spec.permissions[0]) as $d | {
  "apiVersion": "v1",
  "kind": "ServiceAccount",
  "metadata": {
    "name": strenv(SA_NAME),
    "namespace": strenv(TARGET_NS)
  }
}' "${CSV_FILE}"

echo "---"

cat <<EOF | yq -P
  apiVersion: rbac.authorization.k8s.io/v1
  kind: ClusterRoleBinding
  metadata:
    name: descheduler-role-binding
  subjects:
    - kind: ServiceAccount
      name: ${SA_NAME}
      namespace: ${TARGET_NS}
  roleRef:
    apiGroup: rbac.authorization.k8s.io
    kind: ClusterRole
    name: ${CL_ROLE_NAME}
EOF

echo "---"

cat <<EOF | yq -P
  apiVersion: rbac.authorization.k8s.io/v1
  kind: RoleBinding
  metadata:
    name: descheduler-operator-rolebinding
    namespace: ${TARGET_NS}
  subjects:
    - kind: ServiceAccount
      name: ${SA_NAME}
      namespace: ${TARGET_NS}
  roleRef:
    apiGroup: rbac.authorization.k8s.io
    kind: Role
    name: ${ROLE_NAME}
EOF

echo "---"

yq '(.spec.install.spec.deployments[] | select(.name == "descheduler-operator")) as $d | {
  "apiVersion": "apps/v1",
  "kind": "Deployment",
  "metadata": {
    "name": $d.name,
    "namespace": strenv(TARGET_NS)
  },
  "spec": $d.spec
}' "${CSV_FILE}" | \
  yq '.spec.template.spec.containers[0].image = strenv(OPERATOR_IMAGE)' | \
  yq '(.spec.template.spec.containers[0].env[] | select(.name == "RELATED_IMAGE_OPERAND_IMAGE").value) = strenv(OPERAND_IMAGE)' | \
  yq '(.spec.template.spec.containers[0].env[] | select(.name == "RELATED_IMAGE_SOFTTAINTER_IMAGE").value) = strenv(OPERATOR_IMAGE)'

echo "---"

cat <<EOF | yq -P
  apiVersion: v1
  kind: Service
  metadata:
    name: descheduler-operator-metrics
    namespace: ${TARGET_NS}
    annotations:
      service.beta.openshift.io/serving-cert-secret-name: descheduler-operator-serving-cert
    labels:
      name: descheduler-operator
  spec:
    selector:
      name: descheduler-operator
    ports:
    - name: https
      port: 8443
      targetPort: 8443
      protocol: TCP
EOF

echo "---"

cat <<EOF | yq -P
  apiVersion: monitoring.coreos.com/v1
  kind: ServiceMonitor
  metadata:
    name: descheduler-operator
    namespace: ${TARGET_NS}
  spec:
    selector:
      matchLabels:
        name: descheduler-operator
    endpoints:
    - port: https
      scheme: https
      interval: 30s
      bearerTokenFile: /var/run/secrets/kubernetes.io/serviceaccount/token
      tlsConfig:
        caFile: /etc/prometheus/configmaps/serving-certs-ca-bundle/service-ca.crt
        serverName: descheduler-operator-metrics.openshift-kube-descheduler-operator.svc
EOF

echo "---"

yq '.metadata.annotations["alm-examples"]' "${CSV_FILE}" | yq -P '.[0]' | yq '.metadata.namespace = strenv(TARGET_NS)'
