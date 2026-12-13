# shellcheck shell=sh

readonly GVISOR_VERSION='release-20261207.4'
readonly GVISOR_SHA256_X86_64='f157f9b3e4d3697e66fa94fec803355471de95640a7588a4657b300a8bd89556'
readonly GVISOR_SHA256_AARCH64='e1cde8fd4574ab0b12bd1610a2af6b6951f0d520668e601dfa1424ffdb54d1c2'
readonly GVISOR_CACHE_ROOT="${HOME}/.cache/pandoks/gvisor"

ensure_gvisor() {
  ensure_gvisor_docker_arch=$(docker info --format '{{.Architecture}}')
  case "${ensure_gvisor_docker_arch}" in
    x86_64 | amd64)
      ensure_gvisor_arch='x86_64'
      ensure_gvisor_sha256="${GVISOR_SHA256_X86_64}"
      ;;
    aarch64 | arm64)
      ensure_gvisor_arch='aarch64'
      ensure_gvisor_sha256="${GVISOR_SHA256_AARCH64}"
      ;;
    *)
      die "Unsupported Docker architecture for gVisor: ${ensure_gvisor_docker_arch}"
      ;;
  esac

  ensure_gvisor_parent="${GVISOR_CACHE_ROOT}/${GVISOR_VERSION}/${ensure_gvisor_arch}"
  GVISOR_BIN_DIR="${ensure_gvisor_parent}/bin"
  GVISOR_CONFIG_FILE="${GVISOR_CACHE_ROOT}/runsc.toml"

  if [ ! -x "${GVISOR_BIN_DIR}/runsc" ] \
    || [ ! -x "${GVISOR_BIN_DIR}/containerd-shim-runsc-v1" ] \
    || [ ! -d "${GVISOR_BIN_DIR}/gvisor-bin" ]; then
    ensure_gvisor_url="https://github.com/gvisor/gvisor/releases/download/${GVISOR_VERSION}/gvisor-${ensure_gvisor_arch}.tar.bz2"
    mkdir -p "${ensure_gvisor_parent}"
    ensure_gvisor_tmp=$(mktemp -d "${ensure_gvisor_parent}/tmp.XXXXXX")
    ensure_gvisor_tarball="${ensure_gvisor_tmp}/gvisor.tar.bz2"

    echo "Downloading gVisor ${GVISOR_VERSION} (${ensure_gvisor_arch})..."
    if ! curl -fsSL -o "${ensure_gvisor_tarball}" "${ensure_gvisor_url}"; then
      rm -rf "${ensure_gvisor_tmp}"
      die "Failed to download gVisor from ${ensure_gvisor_url}"
    fi

    if command -v sha256sum > /dev/null 2>&1; then
      ensure_gvisor_actual_sha256=$(sha256sum "${ensure_gvisor_tarball}" | awk '{print $1}')
    else
      ensure_gvisor_actual_sha256=$(shasum -a 256 "${ensure_gvisor_tarball}" | awk '{print $1}')
    fi

    if [ "${ensure_gvisor_actual_sha256}" != "${ensure_gvisor_sha256}" ]; then
      rm -rf "${ensure_gvisor_tmp}"
      die "gVisor checksum mismatch: expected ${ensure_gvisor_sha256}, got ${ensure_gvisor_actual_sha256}"
    fi

    mkdir -p "${ensure_gvisor_tmp}/bin"
    if ! tar -xjf "${ensure_gvisor_tarball}" -C "${ensure_gvisor_tmp}/bin"; then
      rm -rf "${ensure_gvisor_tmp}"
      die "Failed to extract gVisor archive"
    fi
    # NOTE: gVisor Sentry re-execs from gvisor-bin/ as an unprivileged user
    chmod -R a+rX "${ensure_gvisor_tmp}/bin"

    rm -rf "${GVISOR_BIN_DIR}"
    mv "${ensure_gvisor_tmp}/bin" "${GVISOR_BIN_DIR}"
    rm -rf "${ensure_gvisor_tmp}"
    log_ok "gVisor ${GVISOR_VERSION} (${ensure_gvisor_arch}) cached"
  fi

  mkdir -p "${GVISOR_CACHE_ROOT}"
  cat > "${GVISOR_CONFIG_FILE}" << 'EOF'
[plugins.'io.containerd.cri.v1.runtime'.containerd.runtimes.runsc]
  runtime_type = "io.containerd.runsc.v1"
EOF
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
  if [ $# -gt 0 ]; then
    die "Unexpected argument for k3d up: $1"
  fi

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

  cmd_k3d_up_k3s_image="rancher/k3s:$(echo 'v1.36.5+k3s1' | tr '+' '-')"
  echo "Using k3s image: ${cmd_k3d_up_k3s_image}"

  echo "Creating k3d cluster 'local-cluster' on network 'pandoks-net'..."
  k3d cluster create local-cluster \
    --image "${cmd_k3d_up_k3s_image}" \
    --servers 3 \
    --agents 3 \
    --registry-create local-registry:12345 \
    --api-port 6444 \
    --k3s-arg "--disable=traefik@server:*" \
    --k3s-arg "--disable=servicelb@server:*" \
    --k3s-arg "--etcd-expose-metrics@server:*" \
    --k3s-node-label "role=sandbox@agent:2" \
    --k3s-arg "--node-taint=role=sandbox:NoSchedule@agent:2" \
    --volume "${GVISOR_BIN_DIR}:/usr/local/bin:ro@agent:2" \
    --volume "${GVISOR_CONFIG_FILE}:/var/lib/rancher/k3s/agent/etc/containerd/config-v3.toml.d/runsc.toml:ro@agent:2" \
    -p "8080:30080@loadbalancer" \
    --network pandoks-net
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
