# shellcheck shell=sh

readonly GVISOR_VERSION='release-20261207.4'
readonly GVISOR_SHA256_X86_64='f157f9b3e4d3697e66fa94fec803355471de95640a7588a4657b300a8bd89556'
readonly GVISOR_SHA256_AARCH64='e1cde8fd4574ab0b12bd1610a2af6b6951f0d520668e601dfa1424ffdb54d1c2'
readonly GVISOR_CACHE_ROOT="${HOME}/.pandoks/gvisor"
readonly GVISOR_CONFIG_FILE="${GVISOR_CACHE_ROOT}/runsc.toml"
readonly SANDBOX_FIREWALL_ENTRYPOINT_FILE="${GVISOR_CACHE_ROOT}/sandbox-firewall.sh"
readonly ARDIA_SECCOMP_DIR="${HOME}/.pandoks/ardia"

ensure_gvisor() {
  ensure_gvisor_arch=$(docker info --format '{{.Architecture}}')
  case "${ensure_gvisor_arch}" in
    x86_64) ensure_gvisor_sha256="${GVISOR_SHA256_X86_64}" ;;
    aarch64) ensure_gvisor_sha256="${GVISOR_SHA256_AARCH64}" ;;
    *) die "Unsupported Docker architecture for gVisor: ${ensure_gvisor_arch}" ;;
  esac

  ensure_gvisor_version_dir="${GVISOR_CACHE_ROOT}/${GVISOR_VERSION}/${ensure_gvisor_arch}"
  GVISOR_BIN_DIR="${ensure_gvisor_version_dir}/bin"

  if [ ! -x "${GVISOR_BIN_DIR}/runsc" ]; then
    ensure_gvisor_url="https://github.com/gvisor/gvisor/releases/download/${GVISOR_VERSION}/gvisor-${ensure_gvisor_arch}.tar.bz2"
    ensure_gvisor_staging_dir="${ensure_gvisor_version_dir}/staging"
    ensure_gvisor_tarball="${ensure_gvisor_version_dir}/gvisor.tar.bz2"

    rm -rf "${ensure_gvisor_staging_dir}" "${ensure_gvisor_tarball}"
    mkdir -p "${ensure_gvisor_staging_dir}"

    echo "Downloading gVisor ${GVISOR_VERSION} (${ensure_gvisor_arch})..."
    curl -fsSL -o "${ensure_gvisor_tarball}" "${ensure_gvisor_url}"
    printf '%s  %s\n' "${ensure_gvisor_sha256}" "${ensure_gvisor_tarball}" | sha256sum -c --strict --quiet -

    tar -xjf "${ensure_gvisor_tarball}" -C "${ensure_gvisor_staging_dir}"
    rm -f "${ensure_gvisor_tarball}"

    rm -rf "${GVISOR_BIN_DIR}" "${GVISOR_CONFIG_FILE}"
    mv "${ensure_gvisor_staging_dir}" "${GVISOR_BIN_DIR}"
    log_ok "gVisor ${GVISOR_VERSION} (${ensure_gvisor_arch}) cached"
  fi

  cat > "${GVISOR_CONFIG_FILE}" << 'EOF'
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc]
  runtime_type = "io.containerd.runsc.v1"
EOF

  # NOTE: k3s's embedded kube-router is IPv4-only and accepts ICMP echo before default-deny; drop both from cni0
  cat > "${SANDBOX_FIREWALL_ENTRYPOINT_FILE}" << 'EOF'
#!/bin/sh
set -eu
nft -f - << 'NFT'
add table inet sandbox
flush table inet sandbox
table inet sandbox {
  chain prerouting {
    type filter hook prerouting priority raw; policy accept;
    iifname "cni0" meta nfproto ipv6 drop
    iifname "cni0" ip protocol icmp drop
  }
}
NFT
EOF
  chmod 755 "${SANDBOX_FIREWALL_ENTRYPOINT_FILE}"
}

cmd_deps() {
  [ $# -ge 1 ] || usage_deps 1
  cmd_deps_subcmd="$1"
  shift
  [ $# -eq 0 ] || die "Unexpected argument for deps ${cmd_deps_subcmd}: $1"

  case "${cmd_deps_subcmd}" in
    up)
      echo "Starting docker compose dependencies..."
      docker compose -f ./docker-compose.yaml -p deps up -d
      log_ok "docker compose dependencies started"
      ;;
    down)
      echo "Stopping docker compose dependencies..."
      docker compose -f ./docker-compose.yaml -p deps down
      log_ok "docker compose dependencies stopped"
      ;;
    destroy)
      echo "Removing docker compose dependencies and their volumes..."
      docker compose -f ./docker-compose.yaml -p deps down --volumes
      log_ok "docker compose dependencies and volumes removed"
      ;;
    restart)
      echo "Restarting docker compose dependencies..."
      docker compose -f ./docker-compose.yaml -p deps down
      docker compose -f ./docker-compose.yaml -p deps up -d
      log_ok "docker compose dependencies restarted"
      ;;
    help | --help | -h) usage_deps ;;
    *)
      log_error "Unknown deps subcommand '${cmd_deps_subcmd}'"
      usage_deps 1
      ;;
  esac
}

cmd_k3d_up() {
  cmd_k3d_up_ardia=true

  while [ $# -gt 0 ]; do
    case "$1" in
      --skip-ardia)
        cmd_k3d_up_ardia=false
        shift
        ;;
      *) die "Unexpected argument for k3d up: $1" ;;
    esac
  done

  if k3d cluster list 2> /dev/null | grep -q "^local-cluster"; then
    echo "k3d cluster 'local-cluster' already exists. Skipping creation."
    return 0
  fi

  if ! docker network inspect pandoks-net > /dev/null 2>&1; then
    log_error "docker network 'pandoks-net' not found."
    printf "Run 'docker compose up -d' first to create the network.\n" >&2
    return 1
  fi

  ensure_gvisor

  if [ "${cmd_k3d_up_ardia}" = true ]; then
    echo "Building the Ardia seccomp profile..."
    docker build --target seccomp --output "${ARDIA_SECCOMP_DIR}" "${REPO_ROOT}/packages/sandbox/ardia"
    set -- \
      --k3s-node-label "sandbox.pandoks.com/ardia=true@agent:2" \
      --volume "${ARDIA_SECCOMP_DIR}/ardia.json:/var/lib/kubelet/seccomp/ardia.json:ro@agent:2"
  fi

  cmd_k3d_up_k3s_image="rancher/k3s:$(echo 'v1.36.5+k3s1' | tr '+' '-')"
  echo "Using k3s image: ${cmd_k3d_up_k3s_image}"

  echo "Creating k3d cluster 'local-cluster' on network 'pandoks-net'..."
  k3d cluster create local-cluster \
    --image "${cmd_k3d_up_k3s_image}" \
    --servers 1 \
    --agents 5 \
    --registry-create local-registry:12345 \
    --api-port 6444 \
    --k3s-arg "--disable=traefik@server:*" \
    --k3s-arg "--disable=servicelb@server:*" \
    --k3s-arg "--cluster-init@server:0" \
    --k3s-arg "--etcd-expose-metrics@server:*" \
    --k3s-node-label "role=sandbox@agent:2" \
    --k3s-arg "--node-taint=role=sandbox:NoSchedule@agent:2" \
    --volume "${GVISOR_BIN_DIR}:/usr/local/bin:ro@agent:2" \
    --volume "${GVISOR_CONFIG_FILE}:/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/runsc.toml:ro@agent:2" \
    --volume "${SANDBOX_FIREWALL_ENTRYPOINT_FILE}:/bin/k3d-entrypoint-sandbox-firewall.sh:ro@agent:2" \
    -p "8080:30080@loadbalancer" \
    --network pandoks-net \
    "$@"
  log_ok "k3d cluster created"
}

cmd_k3d_down() {
  if [ $# -gt 0 ]; then
    die "Unexpected argument for k3d down: $1"
  fi

  if ! k3d cluster list 2> /dev/null | grep -q "^local-cluster"; then
    echo "k3d cluster 'local-cluster' not found. Nothing to delete."
    return 0
  fi

  echo "Deleting k3d cluster 'local-cluster'..."
  k3d cluster delete local-cluster
  log_ok "k3d cluster deleted"
}

cmd_k3d_start() {
  if [ $# -gt 0 ]; then
    die "Unexpected argument for k3d start: $1"
  fi

  if ! k3d cluster list 2> /dev/null | grep -q "^local-cluster"; then
    echo "k3d cluster 'local-cluster' not found. Nothing to start."
    return 0
  fi

  echo "Starting k3d cluster 'local-cluster'..."
  k3d cluster start local-cluster
  log_ok "k3d cluster started"
}

cmd_k3d_stop() {
  if [ $# -gt 0 ]; then
    die "Unexpected argument for k3d stop: $1"
  fi

  if ! k3d cluster list 2> /dev/null | grep -q "^local-cluster"; then
    echo "k3d cluster 'local-cluster' not found. Nothing to stop."
    return 0
  fi

  echo "Stopping k3d cluster 'local-cluster'..."
  k3d cluster stop local-cluster
  log_ok "k3d cluster stopped"
}

cmd_k3d_restart() {
  if [ $# -gt 0 ]; then
    die "Unexpected argument for k3d restart: $1"
  fi

  if ! k3d cluster list 2> /dev/null | grep -q "^local-cluster"; then
    echo "k3d cluster 'local-cluster' not found. Nothing to restart."
    return 0
  fi

  echo "Restarting k3d cluster 'local-cluster'..."
  cmd_k3d_stop
  cmd_k3d_start
  log_ok "k3d cluster restarted"
}

cmd_k3d() {
  [ $# -ge 1 ] || usage_k3d 1
  cmd_k3d_subcmd="$1"
  shift

  case "${cmd_k3d_subcmd}" in
    up) cmd_k3d_up "$@" ;;
    down) cmd_k3d_down "$@" ;;
    start) cmd_k3d_start "$@" ;;
    stop) cmd_k3d_stop "$@" ;;
    restart) cmd_k3d_restart "$@" ;;
    deps) cmd_deps "$@" ;;
    help | --help | -h) usage_k3d ;;
    *)
      log_error "Unknown k3d subcommand '${cmd_k3d_subcmd}'"
      usage_k3d 1
      ;;
  esac
}
