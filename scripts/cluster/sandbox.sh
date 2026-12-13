# shellcheck shell=sh

readonly SANDBOX_NAMESPACE='sandbox'
readonly SANDBOX_WARM_POOL='sandbox'
readonly SANDBOX_CONTAINER='sandbox'
readonly SANDBOX_DEFAULT_TTL='1h'
readonly SANDBOX_DEFAULT_TIMEOUT='120s'
readonly SANDBOX_LOCAL_CONTEXT='k3d-local-cluster'
readonly SANDBOX_DEV_CONTEXT='dev-cluster.tailb2c81d.ts.net'

SANDBOX_CONTEXT=''
SANDBOX_CLEANUP_CLAIM=''
SANDBOX_CHILD_PID=''
SANDBOX_CREATED_CLAIM=''
SANDBOX_CREATED_POD=''

sandbox_kubectl() {
  kubectl --context "${SANDBOX_CONTEXT}" -n "${SANDBOX_NAMESPACE}" "$@"
}

sandbox_parse_duration() {
  sandbox_parse_duration_raw="$1"
  sandbox_parse_duration_flag="$2"

  case "${sandbox_parse_duration_raw}" in
    '' | *[!0-9smh]*)
      die "Invalid ${sandbox_parse_duration_flag} '${sandbox_parse_duration_raw}' (use <N><s|m|h>, e.g. 30m, 1h)"
      ;;
  esac

  sandbox_parse_duration_unit="${sandbox_parse_duration_raw#"${sandbox_parse_duration_raw%?}"}"
  sandbox_parse_duration_num="${sandbox_parse_duration_raw%?}"

  case "${sandbox_parse_duration_num}" in
    '' | 0* | *[!0-9]*)
      die "Invalid ${sandbox_parse_duration_flag} '${sandbox_parse_duration_raw}' (use a positive integer with s, m, or h, e.g. 30m, 1h)"
      ;;
  esac

  case "${sandbox_parse_duration_unit}" in
    s) printf '%s\n' "${sandbox_parse_duration_num}" ;;
    m) printf '%s\n' "$((sandbox_parse_duration_num * 60))" ;;
    h) printf '%s\n' "$((sandbox_parse_duration_num * 3600))" ;;
    *)
      die "Invalid ${sandbox_parse_duration_flag} '${sandbox_parse_duration_raw}' (use <N><s|m|h>, e.g. 30m, 1h)"
      ;;
  esac
}

sandbox_shutdown_time() {
  sandbox_shutdown_time_seconds="$1"
  jq -rn --argjson ttl "${sandbox_shutdown_time_seconds}" \
    '(now | floor) + $ttl | strftime("%Y-%m-%dT%H:%M:%SZ")'
}

sandbox_wait_pod_gone() {
  sandbox_wait_pod_gone_pod="$1"
  sandbox_wait_pod_gone_err=''
  sandbox_wait_pod_gone_rc=0

  sandbox_wait_pod_gone_err=$(sandbox_kubectl wait --for=delete "pod/${sandbox_wait_pod_gone_pod}" --timeout=60s 2>&1) \
    || sandbox_wait_pod_gone_rc=$?

  if [ "${sandbox_wait_pod_gone_rc}" -ne 0 ]; then
    case "${sandbox_wait_pod_gone_err}" in
      *NotFound* | *"not found"*) return 0 ;;
      *)
        printf '%s\n' "${sandbox_wait_pod_gone_err}" >&2
        log_error "Failed waiting for pod '${sandbox_wait_pod_gone_pod}' to be deleted"
        return 1
        ;;
    esac
  fi
}

sandbox_delete_claim() {
  sandbox_delete_claim_name="$1"
  sandbox_delete_claim_ignore="${2:-false}"

  sandbox_delete_claim_pod=''
  if [ "${sandbox_delete_claim_ignore}" = 'true' ]; then
    sandbox_delete_claim_pod=$(sandbox_kubectl get sandboxclaim "${sandbox_delete_claim_name}" \
      -o 'jsonpath={.status.sandbox.name}' 2> /dev/null || true)
    sandbox_kubectl delete sandboxclaim "${sandbox_delete_claim_name}" \
      --ignore-not-found --wait=true --timeout=60s > /dev/null
  else
    sandbox_delete_claim_json=$(sandbox_kubectl get sandboxclaim "${sandbox_delete_claim_name}" -o json) \
      || return 1
    sandbox_delete_claim_pod=$(printf '%s\n' "${sandbox_delete_claim_json}" | jq -r '.status.sandbox.name // ""')
    sandbox_kubectl delete sandboxclaim "${sandbox_delete_claim_name}" \
      --wait=true --timeout=60s > /dev/null
  fi

  if [ -n "${sandbox_delete_claim_pod}" ]; then
    sandbox_wait_pod_gone "${sandbox_delete_claim_pod}"
  fi
}

sandbox_diagnose_claim() {
  sandbox_diagnose_claim_name="$1"
  sandbox_diagnose_claim_reported=false

  sandbox_diagnose_claim_json=$(sandbox_kubectl get sandboxclaim "${sandbox_diagnose_claim_name}" -o json 2> /dev/null || true)
  if [ -n "${sandbox_diagnose_claim_json}" ]; then
    sandbox_diagnose_claim_cond=$(printf '%s\n' "${sandbox_diagnose_claim_json}" | jq -r '
      (.status.conditions // [] | map(select(.type == "Ready")) | .[0]) // empty |
      "\(.reason // "Unknown"): \(.message // "")"
    ')
    if [ -n "${sandbox_diagnose_claim_cond}" ]; then
      log_error "Claim '${sandbox_diagnose_claim_name}' Ready condition: ${sandbox_diagnose_claim_cond}"
      sandbox_diagnose_claim_reported=true
    fi

    if [ "${sandbox_diagnose_claim_reported}" = 'false' ]; then
      sandbox_diagnose_claim_pod=$(printf '%s\n' "${sandbox_diagnose_claim_json}" | jq -r '.status.sandbox.name // ""')
      if [ -n "${sandbox_diagnose_claim_pod}" ]; then
        sandbox_diagnose_claim_sbx_cond=$(sandbox_kubectl get sandbox "${sandbox_diagnose_claim_pod}" -o json 2> /dev/null \
          | jq -r '(.status.conditions // [] | map(select(.type == "Ready")) | .[0]) // empty | "\(.reason // "Unknown"): \(.message // "")"' 2> /dev/null || true)
        if [ -n "${sandbox_diagnose_claim_sbx_cond}" ]; then
          log_error "Sandbox '${sandbox_diagnose_claim_pod}' Ready condition: ${sandbox_diagnose_claim_sbx_cond}"
          sandbox_diagnose_claim_reported=true
        fi
      fi
    fi
  fi

  if [ "${sandbox_diagnose_claim_reported}" = 'false' ]; then
    sandbox_diagnose_claim_events=$(sandbox_kubectl get events \
      --field-selector type=Warning --sort-by=.lastTimestamp \
      -o 'jsonpath={range .items[*]}{.involvedObject.kind}/{.involvedObject.name}: {.reason}: {.message}{"\n"}{end}' 2> /dev/null \
      | tail -n 3 || true)
    if [ -n "${sandbox_diagnose_claim_events}" ]; then
      printf '%s\n' "${sandbox_diagnose_claim_events}" >&2
    fi
  fi
}

sandbox_on_signal() {
  sandbox_on_signal_code="$1"
  trap '' INT TERM HUP

  if [ -n "${SANDBOX_CHILD_PID}" ]; then
    kill "${SANDBOX_CHILD_PID}" 2> /dev/null || true
    wait "${SANDBOX_CHILD_PID}" 2> /dev/null || true
    SANDBOX_CHILD_PID=''
  fi

  if [ -n "${SANDBOX_CLEANUP_CLAIM}" ]; then
    sandbox_delete_claim "${SANDBOX_CLEANUP_CLAIM}" true || true
    SANDBOX_CLEANUP_CLAIM=''
  fi

  exit "${sandbox_on_signal_code}"
}

sandbox_create_claim() {
  sandbox_create_claim_ttl_s="$1"
  sandbox_create_claim_timeout_s="$2"

  SANDBOX_CREATED_CLAIM=''
  SANDBOX_CREATED_POD=''

  sandbox_create_claim_shutdown=$(sandbox_shutdown_time "${sandbox_create_claim_ttl_s}")
  sandbox_create_claim_name=$(
    sandbox_kubectl create -f - -o 'jsonpath={.metadata.name}' << EOF
apiVersion: extensions.agents.x-k8s.io/v1beta1
kind: SandboxClaim
metadata:
  generateName: sandbox-
  namespace: ${SANDBOX_NAMESPACE}
spec:
  warmPoolRef:
    name: ${SANDBOX_WARM_POOL}
  lifecycle:
    shutdownTime: "${sandbox_create_claim_shutdown}"
    shutdownPolicy: Delete
EOF
  ) || die "Failed to create sandbox claim"

  [ -n "${sandbox_create_claim_name}" ] || die "Sandbox claim creation returned no name"
  SANDBOX_CLEANUP_CLAIM="${sandbox_create_claim_name}"

  sandbox_kubectl wait --for=condition=Ready \
    "sandboxclaim/${sandbox_create_claim_name}" \
    --timeout="${sandbox_create_claim_timeout_s}s" > /dev/null 2>&1 &
  SANDBOX_CHILD_PID=$!
  sandbox_create_claim_wait_rc=0
  wait "${SANDBOX_CHILD_PID}" || sandbox_create_claim_wait_rc=$?
  SANDBOX_CHILD_PID=''

  if [ "${sandbox_create_claim_wait_rc}" -ne 0 ]; then
    sandbox_diagnose_claim "${sandbox_create_claim_name}"
    sandbox_delete_claim "${sandbox_create_claim_name}" true || true
    SANDBOX_CLEANUP_CLAIM=''
    die "Timed out after ${sandbox_create_claim_timeout_s}s waiting for sandbox '${sandbox_create_claim_name}' to become Ready"
  fi

  sandbox_create_claim_pod=$(sandbox_kubectl get sandboxclaim "${sandbox_create_claim_name}" \
    -o 'jsonpath={.status.sandbox.name}') || {
    sandbox_delete_claim "${sandbox_create_claim_name}" true || true
    SANDBOX_CLEANUP_CLAIM=''
    die "Failed to read backing pod for sandbox '${sandbox_create_claim_name}'"
  }

  if [ -z "${sandbox_create_claim_pod}" ]; then
    sandbox_delete_claim "${sandbox_create_claim_name}" true || true
    SANDBOX_CLEANUP_CLAIM=''
    die "Sandbox '${sandbox_create_claim_name}' is Ready but has no backing pod name"
  fi

  SANDBOX_CREATED_CLAIM="${sandbox_create_claim_name}"
  SANDBOX_CREATED_POD="${sandbox_create_claim_pod}"
}

sandbox_resolve_pod() {
  sandbox_resolve_pod_name="$1"
  sandbox_resolve_pod_json=$(sandbox_kubectl get sandboxclaim "${sandbox_resolve_pod_name}" -o json) \
    || return 1

  sandbox_resolve_pod_pod=$(printf '%s\n' "${sandbox_resolve_pod_json}" | jq -r '.status.sandbox.name // ""')
  if [ -z "${sandbox_resolve_pod_pod}" ]; then
    die "Sandbox '${sandbox_resolve_pod_name}' is not ready (no backing pod)"
  fi

  printf '%s\n' "${sandbox_resolve_pod_pod}"
}

cmd_sandbox_create() {
  cmd_sandbox_create_ttl="${SANDBOX_DEFAULT_TTL}"
  cmd_sandbox_create_timeout="${SANDBOX_DEFAULT_TIMEOUT}"

  while [ $# -gt 0 ]; do
    case "$1" in
      --ttl)
        [ $# -ge 2 ] || die "Missing value for --ttl"
        cmd_sandbox_create_ttl="$2"
        shift 2
        ;;
      --ttl=*)
        cmd_sandbox_create_ttl="${1#--ttl=}"
        shift
        ;;
      --timeout)
        [ $# -ge 2 ] || die "Missing value for --timeout"
        cmd_sandbox_create_timeout="$2"
        shift 2
        ;;
      --timeout=*)
        cmd_sandbox_create_timeout="${1#--timeout=}"
        shift
        ;;
      help | --help | -h) usage_sandbox ;;
      *)
        log_error "Unexpected argument for sandbox create: $1"
        usage_sandbox 1
        ;;
    esac
  done

  cmd_sandbox_create_ttl_s=$(sandbox_parse_duration "${cmd_sandbox_create_ttl}" '--ttl')
  cmd_sandbox_create_timeout_s=$(sandbox_parse_duration "${cmd_sandbox_create_timeout}" '--timeout')

  trap 'sandbox_on_signal 130' INT
  trap 'sandbox_on_signal 143' TERM
  trap 'sandbox_on_signal 129' HUP

  sandbox_create_claim "${cmd_sandbox_create_ttl_s}" "${cmd_sandbox_create_timeout_s}"

  SANDBOX_CLEANUP_CLAIM=''
  trap - INT TERM HUP

  printf '%s\n' "${SANDBOX_CREATED_CLAIM}"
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

  if [ $# -eq 0 ]; then
    if [ ! -t 0 ] || [ ! -t 1 ]; then
      die "No command given and stdin/stdout is not a terminal; pass a command after '--'"
    fi
    cmd_sandbox_exec_pod=$(sandbox_resolve_pod "${cmd_sandbox_exec_name}") || return 1
    cmd_sandbox_exec_rc=0
    sandbox_kubectl exec -it "${cmd_sandbox_exec_pod}" -c "${SANDBOX_CONTAINER}" -- /bin/bash \
      || cmd_sandbox_exec_rc=$?
    return "${cmd_sandbox_exec_rc}"
  fi

  cmd_sandbox_exec_pod=$(sandbox_resolve_pod "${cmd_sandbox_exec_name}") || return 1
  cmd_sandbox_exec_rc=0
  if [ -t 0 ]; then
    sandbox_kubectl exec "${cmd_sandbox_exec_pod}" -c "${SANDBOX_CONTAINER}" -- "$@" \
      || cmd_sandbox_exec_rc=$?
  else
    sandbox_kubectl exec -i "${cmd_sandbox_exec_pod}" -c "${SANDBOX_CONTAINER}" -- "$@" \
      || cmd_sandbox_exec_rc=$?
  fi
  return "${cmd_sandbox_exec_rc}"
}

cmd_sandbox_run() {
  cmd_sandbox_run_ttl="${SANDBOX_DEFAULT_TTL}"
  cmd_sandbox_run_timeout="${SANDBOX_DEFAULT_TIMEOUT}"

  while [ $# -gt 0 ]; do
    case "$1" in
      --ttl)
        [ $# -ge 2 ] || die "Missing value for --ttl"
        cmd_sandbox_run_ttl="$2"
        shift 2
        ;;
      --ttl=*)
        cmd_sandbox_run_ttl="${1#--ttl=}"
        shift
        ;;
      --timeout)
        [ $# -ge 2 ] || die "Missing value for --timeout"
        cmd_sandbox_run_timeout="$2"
        shift 2
        ;;
      --timeout=*)
        cmd_sandbox_run_timeout="${1#--timeout=}"
        shift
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

  cmd_sandbox_run_ttl_s=$(sandbox_parse_duration "${cmd_sandbox_run_ttl}" '--ttl')
  cmd_sandbox_run_timeout_s=$(sandbox_parse_duration "${cmd_sandbox_run_timeout}" '--timeout')

  if [ $# -eq 0 ] && { [ ! -t 0 ] || [ ! -t 1 ]; }; then
    die "No command given and stdin/stdout is not a terminal; pass a command after '--'"
  fi

  trap 'sandbox_on_signal 130' INT
  trap 'sandbox_on_signal 143' TERM
  trap 'sandbox_on_signal 129' HUP

  sandbox_create_claim "${cmd_sandbox_run_ttl_s}" "${cmd_sandbox_run_timeout_s}"

  cmd_sandbox_run_rc=0
  if [ $# -eq 0 ]; then
    sandbox_kubectl exec -it "${SANDBOX_CREATED_POD}" -c "${SANDBOX_CONTAINER}" -- /bin/bash \
      || cmd_sandbox_run_rc=$?
  elif [ -t 0 ]; then
    sandbox_kubectl exec "${SANDBOX_CREATED_POD}" -c "${SANDBOX_CONTAINER}" -- "$@" &
    SANDBOX_CHILD_PID=$!
    wait "${SANDBOX_CHILD_PID}" || cmd_sandbox_run_rc=$?
    SANDBOX_CHILD_PID=''
  else
    sandbox_kubectl exec -i "${SANDBOX_CREATED_POD}" -c "${SANDBOX_CONTAINER}" -- "$@" <&0 &
    SANDBOX_CHILD_PID=$!
    wait "${SANDBOX_CHILD_PID}" || cmd_sandbox_run_rc=$?
    SANDBOX_CHILD_PID=''
  fi

  trap '' INT TERM HUP
  cmd_sandbox_run_cleanup_rc=0
  sandbox_delete_claim "${SANDBOX_CLEANUP_CLAIM}" true || cmd_sandbox_run_cleanup_rc=$?
  SANDBOX_CLEANUP_CLAIM=''
  trap - INT TERM HUP

  if [ "${cmd_sandbox_run_rc}" -ne 0 ]; then
    return "${cmd_sandbox_run_rc}"
  fi
  return "${cmd_sandbox_run_cleanup_rc}"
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

  cmd_sandbox_list_json=$(sandbox_kubectl get sandboxclaims -o json) || return 1

  printf '%s\n' "${cmd_sandbox_list_json}" | jq -r '
    def age:
      ((now | floor) - fromdateiso8601) as $s |
      if $s < 0 then "0s"
      elif $s < 60 then "\($s)s"
      elif $s < 3600 then "\($s / 60 | floor)m"
      elif $s < 86400 then "\($s / 3600 | floor)h"
      else "\($s / 86400 | floor)d"
      end;
    ["NAME", "READY", "AGE", "EXPIRES"],
    (.items[] | [
      .metadata.name,
      ((.status.conditions // [] | map(select(.type == "Ready")) | .[0].status) // "Unknown"),
      (.metadata.creationTimestamp | if . then age else "-" end),
      (.spec.lifecycle.shutdownTime // "-")
    ])
    | @tsv
  ' | awk -F '\t' '
    {
      for (i = 1; i <= NF; i++) {
        cell[NR, i] = $i
        if (length($i) > width[i]) width[i] = length($i)
      }
      cols = NF
    }
    END {
      for (r = 1; r <= NR; r++) {
        for (c = 1; c <= cols; c++) {
          if (c < cols) printf "%-*s  ", width[c], cell[r, c]
          else printf "%s\n", cell[r, c]
        }
      }
    }
  '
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
  [ $# -eq 0 ] || die "Unexpected argument for sandbox delete: $1"

  sandbox_delete_claim "${cmd_sandbox_delete_name}" false
}

cmd_sandbox() {
  [ $# -ge 1 ] || usage_sandbox 1
  cmd_sandbox_env="$1"
  shift

  case "${cmd_sandbox_env}" in
    local) SANDBOX_CONTEXT="${SANDBOX_LOCAL_CONTEXT}" ;;
    dev) SANDBOX_CONTEXT="${SANDBOX_DEV_CONTEXT}" ;;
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
