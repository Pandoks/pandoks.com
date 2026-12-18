#!/bin/sh

set -eu

directory="$(CDPATH='' cd -- "$(dirname "$0")" && pwd)"
. "${directory}/../../../scripts/lib/font.sh"
. "${directory}/../../../scripts/lib/log.sh"

profile=$(mktemp)
trap 'rm -f "${profile}"' EXIT
"${directory}/../seccomp.sh" kubernetes > "${profile}"

target=/var/lib/kubelet/seccomp/ardia.json
nodes=$(kubectl --context k3d-local-cluster get nodes -o 'jsonpath={.items[*].metadata.name}')
[ -n "${nodes}" ] || die "No nodes in k3d-local-cluster"
for node in ${nodes}; do
  case "${node}" in
    k3d-local-cluster-server-[0-9]* | k3d-local-cluster-agent-[0-9]*) ;;
    *) die "Unexpected k3d node: ${node}" ;;
  esac
  docker exec "${node}" mkdir -p /var/lib/kubelet/seccomp
  if docker exec "${node}" test -e "${target}"; then
    docker exec "${node}" cat "${target}" | cmp -s "${profile}" - || die "Different profile at ${node}:${target}"
  else
    docker cp "${profile}" "${node}:${target}"
  fi
done
