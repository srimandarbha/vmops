#!/usr/bin/env bash
set -euo pipefail

# Sets up a lightweight local kind + KubeVirt + CDI cluster (~3-4 GiB RAM)
# suitable for testing oc-vmfix end-to-end on a 15 GiB RAM laptop with nested KVM.
#
# Note: Upstream KubeVirt does NOT enforce OpenShift's restricted-v2 SCC; still run
# a final non-admin SCC check on a real non-prod OpenShift cluster before production waves.

CLUSTER_NAME="${CLUSTER_NAME:-vmfix-local}"
TEST_NS="${TEST_NS:-vmfix-test}"
KUBEVIRT_VERSION="${KUBEVIRT_VERSION:-v1.3.1}"
CDI_VERSION="${CDI_VERSION:-v1.60.3}"
GUESTFS_IMAGE="quay.io/kubevirt/libguestfs-tools:${KUBEVIRT_VERSION}"

if ! command -v kind >/dev/null 2>&1; then
  cat >&2 <<'EOF'
ERROR: 'kind' is not installed.
Install locally without sudo:
  mkdir -p ~/.local/bin
  curl -Lo ~/.local/bin/kind https://kind.sigs.k8s.io/dl/v0.24.0/kind-linux-amd64
  chmod +x ~/.local/bin/kind
EOF
  exit 1
fi

if ! command -v oc >/dev/null 2>&1 && ! command -v kubectl >/dev/null 2>&1; then
  echo "ERROR: 'oc' or 'kubectl' is required." >&2
  exit 1
fi
CLI="oc"
command -v oc >/dev/null 2>&1 || CLI="kubectl"

if [[ -n "${KIND_EXPERIMENTAL_PROVIDER:-}" ]]; then
  echo "Using KIND_EXPERIMENTAL_PROVIDER=$KIND_EXPERIMENTAL_PROVIDER"
elif ! command -v docker >/dev/null 2>&1 && command -v podman >/dev/null 2>&1; then
  export KIND_EXPERIMENTAL_PROVIDER=podman
  echo "Docker not found; using podman (KIND_EXPERIMENTAL_PROVIDER=podman)."
fi

USE_KVM=true
if [[ ! -r /dev/kvm || ! -w /dev/kvm ]]; then
  USE_KVM=false
  echo "WARN: /dev/kvm not accessible; KubeVirt will fall back to software emulation (pass --no-kvm to oc vmfix)."
fi

echo "[1/5] Creating kind cluster '$CLUSTER_NAME'..."
if kind get clusters | grep -qx "$CLUSTER_NAME"; then
  echo "Cluster '$CLUSTER_NAME' already exists; reusing."
else
  kind create cluster --name "$CLUSTER_NAME"
fi

echo "[2/5] Installing KubeVirt ${KUBEVIRT_VERSION}..."
"$CLI" apply -f "https://github.com/kubevirt/kubevirt/releases/download/${KUBEVIRT_VERSION}/kubevirt-operator.yaml"
"$CLI" apply -f "https://github.com/kubevirt/kubevirt/releases/download/${KUBEVIRT_VERSION}/kubevirt-cr.yaml"

if [[ "$USE_KVM" == "false" ]]; then
  "$CLI" -n kubevirt patch kubevirt kubevirt --type=merge \
    --patch '{"spec":{"configuration":{"developerConfiguration":{"useEmulation":true}}}}'
fi

echo "Waiting for KubeVirt to become Available (may take 2-4 minutes)..."
"$CLI" -n kubevirt wait kv kubevirt --for condition=Available --timeout=300s

echo "[3/5] Installing CDI ${CDI_VERSION}..."
"$CLI" apply -f "https://github.com/kubevirt/containerized-data-importer/releases/download/${CDI_VERSION}/cdi-operator.yaml"
"$CLI" apply -f "https://github.com/kubevirt/containerized-data-importer/releases/download/${CDI_VERSION}/cdi-cr.yaml"
"$CLI" -n cdi wait cdi cdi --for condition=Available --timeout=300s

echo "[4/5] Creating namespace '${TEST_NS}' and applying deploy/rbac.yaml..."
"$CLI" create namespace "$TEST_NS" --dry-run=client -o yaml | "$CLI" apply -f -
if [[ -f deploy/rbac.yaml ]]; then
  "$CLI" apply -f deploy/rbac.yaml
fi

echo "[5/5] Ready! Next steps to test oc-vmfix:"
cat <<EOF

  # Create a reusable root password secret:
  ${CLI} create secret generic vmfix-rootpw -n ${TEST_NS} --from-literal=rootpw='TempPass123!'

  # Run dry-run / inspect / apply against a test PVC-backed VM in ${TEST_NS}:
  oc vmfix <test-vm> -n ${TEST_NS} --interface ens192 --dry-run --guestfs-image ${GUESTFS_IMAGE}$( [[ "$USE_KVM" == "false" ]] && echo " --no-kvm" )
  oc vmfix inspect <test-vm> -n ${TEST_NS} --guestfs-image ${GUESTFS_IMAGE}$( [[ "$USE_KVM" == "false" ]] && echo " --no-kvm" )
  oc vmfix <test-vm> -n ${TEST_NS} --guestfs-image ${GUESTFS_IMAGE}$( [[ "$USE_KVM" == "false" ]] && echo " --no-kvm" )

  # Clean up when finished:
  ./hack/teardown-kind-kubevirt.sh
EOF
