# shellcheck shell=sh

readonly SANDBOX_NAMESPACE='sandbox'
readonly SANDBOX_DEFAULT_TTL='1h'

SANDBOX_CONTEXT=''
SANDBOX_CLEANUP_CLAIM=''
SANDBOX_CHILD_PID=''
SANDBOX_REPOSITORIES=''

sandbox_kubectl() {
  kubectl --context "${SANDBOX_CONTEXT}" -n "${SANDBOX_NAMESPACE}" "$@"
}

sandbox_parse_duration() {
  sandbox_parse_duration_raw="$1"
  sandbox_parse_duration_unit="${sandbox_parse_duration_raw#"${sandbox_parse_duration_raw%?}"}"
  sandbox_parse_duration_num="${sandbox_parse_duration_raw%?}"

  case "${sandbox_parse_duration_num}" in
    '' | 0* | *[!0-9]*)
      die "Invalid --ttl '${sandbox_parse_duration_raw}' (use a positive integer with s, m, or h, e.g. 30m, 1h)"
      ;;
  esac

  case "${sandbox_parse_duration_unit}" in
    s) printf '%s\n' "${sandbox_parse_duration_num}" ;;
    m) printf '%s\n' "$((sandbox_parse_duration_num * 60))" ;;
    h) printf '%s\n' "$((sandbox_parse_duration_num * 3600))" ;;
    *)
      die "Invalid --ttl '${sandbox_parse_duration_raw}' (use <N><s|m|h>, e.g. 30m, 1h)"
      ;;
  esac
}

sandbox_add_repository() {
  [ $# -ge 2 ] || die "Missing value for --repo"
  case "$2" in
    '' | *[!A-Za-z0-9._-]*) die "Invalid --repo '$2' (use a repository name without the owner)" ;;
  esac
  SANDBOX_REPOSITORIES="${SANDBOX_REPOSITORIES:+${SANDBOX_REPOSITORIES},}$2"
}

sandbox_cleanup_on_exit() {
  sandbox_cleanup_on_exit_rc=$?
  trap '' HUP INT QUIT TERM PIPE

  if [ -n "${SANDBOX_CHILD_PID}" ]; then
    kill "${SANDBOX_CHILD_PID}" 2> /dev/null || true
    wait "${SANDBOX_CHILD_PID}" 2> /dev/null || true
  fi

  if [ -n "${SANDBOX_CLEANUP_CLAIM}" ]; then
    if ! sandbox_kubectl delete sandboxclaim "${SANDBOX_CLEANUP_CLAIM}" \
      --ignore-not-found --cascade=foreground --timeout=60s > /dev/null; then
      log_error "Failed to delete sandbox '${SANDBOX_CLEANUP_CLAIM}'"
      [ "${sandbox_cleanup_on_exit_rc}" -ne 0 ] || exit 1
    fi
  fi
}

sandbox_create_claim() {
  sandbox_create_claim_ttl_s="$1"

  sandbox_create_claim_shutdown=$(jq -rn --argjson ttl "${sandbox_create_claim_ttl_s}" \
    '(now | floor) + $ttl | strftime("%Y-%m-%dT%H:%M:%SZ")')
  sandbox_create_claim_name="sandbox-$(dd if=/dev/urandom bs=5 count=1 2> /dev/null | od -An -tx1 | tr -d '[:space:]')"

  trap 'sandbox_cleanup_on_exit' EXIT
  trap 'exit 130' HUP INT QUIT TERM PIPE

  SANDBOX_CLEANUP_CLAIM="${sandbox_create_claim_name}"
  if ! sandbox_kubectl create -f - > /dev/null << EOF
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxClaim
metadata:
  name: ${sandbox_create_claim_name}
${SANDBOX_REPOSITORIES:+  annotations:
    sandbox.pandoks.com/github-repositories: $(yaml_safe_value "${SANDBOX_REPOSITORIES}")}
spec:
  warmPoolRef:
    name: sandbox
  lifecycle:
    shutdownTime: "${sandbox_create_claim_shutdown}"
    shutdownPolicy: Delete
EOF
  then
    die "Failed to create sandbox claim"
  fi

  kubectl --context "${SANDBOX_CONTEXT}" -n "${SANDBOX_NAMESPACE}" wait --for=condition=Ready \
    "sandboxclaim/${sandbox_create_claim_name}" \
    --timeout=120s > /dev/null &
  SANDBOX_CHILD_PID=$!
  if ! wait "${SANDBOX_CHILD_PID}"; then
    SANDBOX_CHILD_PID=''
    if sandbox_create_claim_reason=$(sandbox_kubectl get sandboxclaim "${sandbox_create_claim_name}" \
      -o 'jsonpath={.status.conditions[?(@.type=="Ready")].message}' 2> /dev/null) \
      && [ -n "${sandbox_create_claim_reason}" ]; then
      die "Sandbox '${sandbox_create_claim_name}' did not become Ready: ${sandbox_create_claim_reason}"
    fi
    die "Sandbox '${sandbox_create_claim_name}' did not become Ready"
  fi
  SANDBOX_CHILD_PID=''
}

cmd_sandbox_create() {
  cmd_sandbox_create_ttl="${SANDBOX_DEFAULT_TTL}"

  while [ $# -gt 0 ]; do
    case "$1" in
      --ttl)
        [ $# -ge 2 ] || die "Missing value for --ttl"
        cmd_sandbox_create_ttl="$2"
        shift 2
        ;;
      --repo)
        sandbox_add_repository "$@"
        shift 2
        ;;
      help | --help | -h) usage_sandbox ;;
      *)
        log_error "Unexpected argument for sandbox create: $1"
        usage_sandbox 1
        ;;
    esac
  done

  cmd_sandbox_create_ttl_s=$(sandbox_parse_duration "${cmd_sandbox_create_ttl}")

  sandbox_create_claim "${cmd_sandbox_create_ttl_s}"

  printf '%s\n' "${SANDBOX_CLEANUP_CLAIM}"
  SANDBOX_CLEANUP_CLAIM=''
}

cmd_sandbox_exec() {
  [ $# -ge 1 ] || {
    log_error "Missing sandbox name for exec"
    usage_sandbox 1
  }

  case "$1" in
    help | --help | -h) usage_sandbox ;;
    -*)
      log_error "Unexpected option for sandbox exec: $1"
      usage_sandbox 1
      ;;
  esac

  cmd_sandbox_exec_name="$1"
  shift

  if [ "${1:-}" = '--' ]; then
    shift
  fi

  cmd_sandbox_exec_flags=-i
  if [ -t 0 ] && [ -t 1 ]; then
    cmd_sandbox_exec_flags=-it
    if [ $# -eq 0 ]; then
      set -- /bin/bash
    fi
  elif [ $# -eq 0 ]; then
    die "No command given and stdin/stdout is not a terminal; pass a command after '--'"
  fi

  cmd_sandbox_exec_pod=$(sandbox_kubectl get sandboxclaim "${cmd_sandbox_exec_name}" \
    -o 'jsonpath={.status.sandbox.name}')
  if [ -z "${cmd_sandbox_exec_pod}" ]; then
    die "Sandbox '${cmd_sandbox_exec_name}' is not ready (no backing pod)"
  fi

  exec kubectl --context "${SANDBOX_CONTEXT}" -n "${SANDBOX_NAMESPACE}" \
    exec "${cmd_sandbox_exec_flags}" "${cmd_sandbox_exec_pod}" -- "$@"
}

cmd_sandbox_run() {
  cmd_sandbox_run_ttl="${SANDBOX_DEFAULT_TTL}"

  while [ $# -gt 0 ]; do
    case "$1" in
      --ttl)
        [ $# -ge 2 ] || die "Missing value for --ttl"
        cmd_sandbox_run_ttl="$2"
        shift 2
        ;;
      --repo)
        sandbox_add_repository "$@"
        shift 2
        ;;
      help | --help | -h) usage_sandbox ;;
      --)
        shift
        break
        ;;
      -*)
        log_error "Unexpected option for sandbox run: $1"
        usage_sandbox 1
        ;;
      *) break ;;
    esac
  done

  cmd_sandbox_run_ttl_s=$(sandbox_parse_duration "${cmd_sandbox_run_ttl}")

  cmd_sandbox_run_flags=-i
  if [ -t 0 ] && [ -t 1 ]; then
    cmd_sandbox_run_flags=-it
    if [ $# -eq 0 ]; then
      set -- /bin/bash
    fi
  elif [ $# -eq 0 ]; then
    die "No command given and stdin/stdout is not a terminal; pass a command after '--'"
  fi

  sandbox_create_claim "${cmd_sandbox_run_ttl_s}"

  cmd_sandbox_run_pod=$(sandbox_kubectl get sandboxclaim "${SANDBOX_CLEANUP_CLAIM}" \
    -o 'jsonpath={.status.sandbox.name}')

  exec 3<&0
  kubectl --context "${SANDBOX_CONTEXT}" -n "${SANDBOX_NAMESPACE}" \
    exec "${cmd_sandbox_run_flags}" "${cmd_sandbox_run_pod}" -- "$@" <&3 3<&- &
  SANDBOX_CHILD_PID=$!
  exec 3<&-

  cmd_sandbox_run_status=0
  wait "${SANDBOX_CHILD_PID}" || cmd_sandbox_run_status=$?
  SANDBOX_CHILD_PID=''
  return "${cmd_sandbox_run_status}"
}

cmd_sandbox_list() {
  if [ $# -gt 0 ]; then
    case "$1" in
      help | --help | -h) usage_sandbox ;;
      *)
        log_error "Unexpected argument for sandbox list: $1"
        usage_sandbox 1
        ;;
    esac
  fi

  sandbox_kubectl get sandboxclaims \
    -o 'custom-columns=NAME:.metadata.name,READY:.status.conditions[?(@.type=="Ready")].status,CREATED:.metadata.creationTimestamp,EXPIRES:.spec.lifecycle.shutdownTime'
}

cmd_sandbox_delete() {
  [ $# -ge 1 ] || {
    log_error "Missing sandbox name for delete"
    usage_sandbox 1
  }

  case "$1" in
    help | --help | -h) usage_sandbox ;;
    -*)
      log_error "Unexpected option for sandbox delete: $1"
      usage_sandbox 1
      ;;
  esac

  cmd_sandbox_delete_name="$1"
  shift
  [ $# -eq 0 ] || {
    log_error "Unexpected argument for sandbox delete: $1"
    usage_sandbox 1
  }

  sandbox_kubectl delete sandboxclaim "${cmd_sandbox_delete_name}" \
    --cascade=foreground --timeout=60s > /dev/null
}

cmd_sandbox() {
  [ $# -ge 1 ] || usage_sandbox 1
  cmd_sandbox_env="$1"
  shift

  case "${cmd_sandbox_env}" in
    local) SANDBOX_CONTEXT='k3d-local-cluster' ;;
    dev) SANDBOX_CONTEXT='dev-cluster.tailb2c81d.ts.net' ;;
    prod) die "Sandboxes are not supported on 'prod'; use 'local' or 'dev'" ;;
    help | --help | -h) usage_sandbox ;;
    *)
      log_error "Unknown environment '${cmd_sandbox_env}'. Use 'local' or 'dev'"
      usage_sandbox 1
      ;;
  esac

  [ $# -ge 1 ] || usage_sandbox 1
  cmd_sandbox_subcmd="$1"
  shift

  case "${cmd_sandbox_subcmd}" in
    create) cmd_sandbox_create "$@" ;;
    exec) cmd_sandbox_exec "$@" ;;
    run) cmd_sandbox_run "$@" ;;
    list) cmd_sandbox_list "$@" ;;
    delete) cmd_sandbox_delete "$@" ;;
    help | --help | -h) usage_sandbox ;;
    *)
      log_error "Unknown sandbox subcommand '${cmd_sandbox_subcmd}'"
      usage_sandbox 1
      ;;
  esac
}
