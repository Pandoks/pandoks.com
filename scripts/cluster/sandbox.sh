# shellcheck shell=sh

readonly SANDBOX_NAMESPACE='sandbox'
readonly SANDBOX_DEFAULT_TTL='1h'

SANDBOX_CONTEXT=''
SANDBOX_UNCONFIRMED_CLAIM=''
SANDBOX_CLEANUP_CLAIM=''
SANDBOX_CHILD_PID=''
SANDBOX_REPOSITORIES=''
SANDBOX_TOOLS=''
SANDBOX_TTY=''

sandbox_kubectl() {
  kubectl --context "${SANDBOX_CONTEXT}" -n "${SANDBOX_NAMESPACE}" "$@"
}

sandbox_shutdown_time() {
  sandbox_shutdown_time_raw="$1"
  sandbox_shutdown_time_unit="${sandbox_shutdown_time_raw#"${sandbox_shutdown_time_raw%?}"}"
  sandbox_shutdown_time_num="${sandbox_shutdown_time_raw%?}"

  case "${sandbox_shutdown_time_num}" in
    '' | 0* | *[!0-9]*)
      die "Invalid --ttl '${sandbox_shutdown_time_raw}' (use a positive integer with s, m, or h, e.g. 30m, 1h)"
      ;;
  esac

  case "${sandbox_shutdown_time_unit}" in
    s) sandbox_shutdown_time_unit_s=1 ;;
    m) sandbox_shutdown_time_unit_s=60 ;;
    h) sandbox_shutdown_time_unit_s=3600 ;;
    *)
      die "Invalid --ttl '${sandbox_shutdown_time_raw}' (use <N><s|m|h>, e.g. 30m, 1h)"
      ;;
  esac

  jq -enr --arg num "${sandbox_shutdown_time_num}" --argjson unit "${sandbox_shutdown_time_unit_s}" '
    (now | floor) + ($num | tonumber) * $unit
    | select(. <= ("9999-12-31T23:59:59Z" | fromdate))
    | strftime("%Y-%m-%dT%H:%M:%SZ")' \
    || die "Invalid --ttl '${sandbox_shutdown_time_raw}' (expires after year 9999)"
}

sandbox_add_repository() {
  [ $# -ge 2 ] || die "Missing value for --repo"
  case "$2" in
    '' | . | .. | *[!A-Za-z0-9._-]*) die "Invalid --repo '$2' (use a repository name without the owner)" ;;
  esac
  case ",${SANDBOX_REPOSITORIES}," in
    *,"$2",*) ;;
    *) SANDBOX_REPOSITORIES="${SANDBOX_REPOSITORIES:+${SANDBOX_REPOSITORIES},}$2" ;;
  esac
}

sandbox_add_tool() {
  [ $# -ge 2 ] || die "Missing value for --tool"
  case "$2" in
    '' | run | -* | *- | *[!a-z0-9-]*)
      die "Invalid tool '$2' (use a lowercase DNS label other than 'run')"
      ;;
  esac
  [ "${#2}" -le 55 ] || die "Invalid tool '$2' (max 55 characters)"
  case ",${SANDBOX_TOOLS}," in
    *,"$2",*) ;;
    *) SANDBOX_TOOLS="${SANDBOX_TOOLS:+${SANDBOX_TOOLS},}$2" ;;
  esac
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
  elif [ -n "${SANDBOX_UNCONFIRMED_CLAIM}" ]; then
    log_error "Sandbox '${SANDBOX_UNCONFIRMED_CLAIM}' may exist. Check 'sandbox ${cmd_sandbox_env} status ${SANDBOX_UNCONFIRMED_CLAIM}'."
  fi
}

sandbox_submit_claim() {
  sandbox_submit_claim_shutdown_time="$1"
  shift

  trap 'sandbox_cleanup_on_exit' EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 131' QUIT
  trap 'exit 141' PIPE
  trap 'exit 143' TERM

  SANDBOX_UNCONFIRMED_CLAIM="sandbox-$(dd if=/dev/urandom bs=12 count=1 2> /dev/null | od -An -tx1 | tr -d '[:space:]')"
  SANDBOX_CLEANUP_CLAIM=$(jq -n \
    --arg name "${SANDBOX_UNCONFIRMED_CLAIM}" \
    --arg shutdown_time "${sandbox_submit_claim_shutdown_time}" \
    --arg repos "${SANDBOX_REPOSITORIES}" \
    --arg tools "${SANDBOX_TOOLS}" \
    --args '
      (($ARGS.positional | length) > 0) as $detach |
      (
        (if $repos != "" then { "sandbox.pandoks.com/github-repositories": $repos } else {} end)
        + (if $tools != "" then { "sandbox.pandoks.com/tools": $tools } else {} end)
      ) as $annotations |
      {
        apiVersion: "extensions.agents.x-k8s.io/v1beta1",
        kind: "SandboxClaim",
        metadata: (
          { name: $name }
          + (if ($annotations | length) > 0 then { annotations: $annotations } else {} end)
        ),
        spec: (
          {
            warmPoolRef: { name: (if $detach then "sandbox-run" else "sandbox" end) },
            lifecycle: (
              {
                shutdownTime: $shutdown_time,
                shutdownPolicy: "Delete"
              }
              + (if $detach then { ttlSecondsAfterFinished: 300 } else {} end)
            )
          }
          + (if $detach then {
              env: [{
                containerName: "sandbox",
                name: "SANDBOX_ARGV",
                value: ($ARGS.positional | tojson | @base64)
              }]
            } else {} end)
        )
      }' -- "$@" \
    | sandbox_kubectl create -f - -o 'jsonpath={.metadata.name}') || die "Failed to create sandbox claim"
  SANDBOX_UNCONFIRMED_CLAIM=''
}

sandbox_create_claim() {
  sandbox_submit_claim "$1"

  kubectl --context "${SANDBOX_CONTEXT}" -n "${SANDBOX_NAMESPACE}" wait --for=condition=Ready \
    "sandboxclaim/${SANDBOX_CLEANUP_CLAIM}" \
    --timeout=120s > /dev/null &
  SANDBOX_CHILD_PID=$!
  if ! wait "${SANDBOX_CHILD_PID}"; then
    SANDBOX_CHILD_PID=''
    if sandbox_create_claim_reason=$(sandbox_kubectl get sandboxclaim "${SANDBOX_CLEANUP_CLAIM}" \
      -o 'jsonpath={.status.conditions[?(@.type=="Ready")].message}' 2> /dev/null) \
      && [ -n "${sandbox_create_claim_reason}" ]; then
      die "Sandbox '${SANDBOX_CLEANUP_CLAIM}' did not become Ready: ${sandbox_create_claim_reason}"
    fi
    die "Sandbox '${SANDBOX_CLEANUP_CLAIM}' did not become Ready"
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
      --tool)
        sandbox_add_tool "$@"
        shift 2
        ;;
      help | --help | -h) usage_sandbox ;;
      *)
        log_error "Unexpected argument for sandbox create: $1"
        usage_sandbox 1
        ;;
    esac
  done

  cmd_sandbox_create_shutdown_time=$(sandbox_shutdown_time "${cmd_sandbox_create_ttl}")

  sandbox_create_claim "${cmd_sandbox_create_shutdown_time}"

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
    exec "${cmd_sandbox_exec_flags}" -c sandbox "${cmd_sandbox_exec_pod}" -- "$@"
}

cmd_sandbox_run() {
  cmd_sandbox_run_ttl="${SANDBOX_DEFAULT_TTL}"
  cmd_sandbox_run_detach=false

  while [ $# -gt 0 ]; do
    case "$1" in
      --detach)
        cmd_sandbox_run_detach=true
        shift
        ;;
      --ttl)
        [ $# -ge 2 ] || die "Missing value for --ttl"
        cmd_sandbox_run_ttl="$2"
        shift 2
        ;;
      --repo)
        sandbox_add_repository "$@"
        shift 2
        ;;
      --tool)
        sandbox_add_tool "$@"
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

  cmd_sandbox_run_shutdown_time=$(sandbox_shutdown_time "${cmd_sandbox_run_ttl}")

  if [ "${cmd_sandbox_run_detach}" = true ]; then
    [ $# -gt 0 ] || die "sandbox run --detach requires a command (pass it after '--')"
    sandbox_submit_claim "${cmd_sandbox_run_shutdown_time}" "$@"
    printf '%s\n' "${SANDBOX_CLEANUP_CLAIM}"
    SANDBOX_CLEANUP_CLAIM=''
    return 0
  fi

  cmd_sandbox_run_flags=-i
  if [ "${SANDBOX_TTY}" != false ] && [ -t 0 ] && [ -t 1 ]; then
    cmd_sandbox_run_flags=-it
    if [ $# -eq 0 ]; then
      set -- /bin/bash
    fi
  elif [ $# -eq 0 ]; then
    die "No command given and stdin/stdout is not a terminal; pass a command after '--'"
  fi

  sandbox_create_claim "${cmd_sandbox_run_shutdown_time}"

  cmd_sandbox_run_pod=$(sandbox_kubectl get sandboxclaim "${SANDBOX_CLEANUP_CLAIM}" \
    -o 'jsonpath={.status.sandbox.name}')
  if [ -z "${cmd_sandbox_run_pod}" ]; then
    die "Sandbox '${SANDBOX_CLEANUP_CLAIM}' is not ready (no backing pod)"
  fi

  exec 3<&0
  kubectl --context "${SANDBOX_CONTEXT}" -n "${SANDBOX_NAMESPACE}" \
    exec "${cmd_sandbox_run_flags}" -c sandbox "${cmd_sandbox_run_pod}" -- "$@" <&3 3<&- &
  SANDBOX_CHILD_PID=$!
  exec 3<&-

  cmd_sandbox_run_status=0
  wait "${SANDBOX_CHILD_PID}" || cmd_sandbox_run_status=$?
  SANDBOX_CHILD_PID=''
  return "${cmd_sandbox_run_status}"
}

cmd_sandbox_tool() {
  case "${1:-}" in
    help | --help | -h) usage_sandbox ;;
  esac
  [ $# -eq 1 ] || die "sandbox tool expects one tool name"

  SANDBOX_TTY=false
  cmd_sandbox_run --tool "$1" -- sandbox-run "$1"
}

cmd_sandbox_status() {
  [ $# -ge 1 ] || {
    log_error "Missing sandbox name for status"
    usage_sandbox 1
  }

  case "$1" in
    help | --help | -h) usage_sandbox ;;
    -*)
      log_error "Unexpected option for sandbox status: $1"
      usage_sandbox 1
      ;;
  esac

  cmd_sandbox_status_name="$1"
  shift
  [ $# -eq 0 ] || {
    log_error "Unexpected argument for sandbox status: $1"
    usage_sandbox 1
  }

  cmd_sandbox_status_claim=$(sandbox_kubectl get sandboxclaim "${cmd_sandbox_status_name}" -o json)
  cmd_sandbox_status_pod_name=$(printf '%s' "${cmd_sandbox_status_claim}" | jq -r '.status.sandbox.name // empty')
  cmd_sandbox_status_pod='null'
  if [ -n "${cmd_sandbox_status_pod_name}" ]; then
    cmd_sandbox_status_pod=$(sandbox_kubectl get pod "${cmd_sandbox_status_pod_name}" --ignore-not-found -o json)
    [ -n "${cmd_sandbox_status_pod}" ] || cmd_sandbox_status_pod='null'
  fi

  printf '%s\n%s\n' "${cmd_sandbox_status_claim}" "${cmd_sandbox_status_pod}" | jq -s '
    .[0] as $claim | .[1] as $pod |
    ([$pod.status.containerStatuses[]? | select(.name == "sandbox")][0].state) as $state |
    (
      ($pod.status | select((.reason // "") != ""))
      // $state.terminated
      // ($state.waiting | values | [$pod.status.initContainerStatuses[]?.state.waiting | values][0] // .)
      // ($pod.status.conditions[]? | select(.type == "PodScheduled" and .status == "False"))
      // ($claim.status.conditions[]? | select(.type == "Ready" and .status != "True"))
      // {}
    ) as $diag |
    ($pod.status.phase // "Pending") as $phase |
    {
      name: $claim.metadata.name,
      pod: $claim.status.sandbox.name,
      phase: (
        # NOTE: a run pod stays Running until its sidecar stops, but its main container never restarts.
        if $phase == "Running" and $pod.spec.restartPolicy == "Never" and $state.terminated then
          if $state.terminated.exitCode == 0 then "Succeeded" else "Failed" end
        else $phase end
      ),
      exitCode: $state.terminated.exitCode,
      reason: $diag.reason,
      message: $diag.message,
      expiresAt: $claim.spec.lifecycle.shutdownTime
    }'
}

cmd_sandbox_logs() {
  cmd_sandbox_logs_name=''
  cmd_sandbox_logs_follow=''

  while [ $# -gt 0 ]; do
    case "$1" in
      --follow | -f) cmd_sandbox_logs_follow=-f ;;
      help | --help | -h) usage_sandbox ;;
      '') die "Missing sandbox name for logs" ;;
      -*)
        log_error "Unexpected option for sandbox logs: $1"
        usage_sandbox 1
        ;;
      *)
        [ -z "${cmd_sandbox_logs_name}" ] || {
          log_error "Unexpected argument for sandbox logs: $1"
          usage_sandbox 1
        }
        cmd_sandbox_logs_name="$1"
        ;;
    esac
    shift
  done

  [ -n "${cmd_sandbox_logs_name}" ] || {
    log_error "Missing sandbox name for logs"
    usage_sandbox 1
  }

  cmd_sandbox_logs_pod=$(sandbox_kubectl wait --for='jsonpath={.status.sandbox.name}' \
    "sandboxclaim/${cmd_sandbox_logs_name}" --timeout=30s -o 'jsonpath={.status.sandbox.name}')
  sandbox_kubectl wait --for=create \
    --for='jsonpath={.status.containerStatuses[?(@.name=="sandbox")].containerID}' \
    "pod/${cmd_sandbox_logs_pod}" --timeout=60s > /dev/null \
    || die "Container did not start. Check 'sandbox ${cmd_sandbox_env} status ${cmd_sandbox_logs_name}'."

  exec kubectl --context "${SANDBOX_CONTEXT}" -n "${SANDBOX_NAMESPACE}" \
    logs -c sandbox ${cmd_sandbox_logs_follow:+"${cmd_sandbox_logs_follow}"} "${cmd_sandbox_logs_pod}"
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
    tool) cmd_sandbox_tool "$@" ;;
    status) cmd_sandbox_status "$@" ;;
    logs) cmd_sandbox_logs "$@" ;;
    list) cmd_sandbox_list "$@" ;;
    delete) cmd_sandbox_delete "$@" ;;
    help | --help | -h) usage_sandbox ;;
    *)
      log_error "Unknown sandbox subcommand '${cmd_sandbox_subcmd}'"
      usage_sandbox 1
      ;;
  esac
}
