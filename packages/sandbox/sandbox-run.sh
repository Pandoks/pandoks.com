#!/bin/sh

set -eu

if [ -d /etc/workspace ]; then
  readonly MANAGED=1
  readonly GATEWAY_URL='https://10.43.0.50:8082'
  readonly TOKEN_FILE='/etc/workspace/run_token'
  readonly CA_FILE='/etc/workspace/ca.crt'
else
  readonly MANAGED=0
  readonly GATEWAY_URL='https://10.43.0.50:8080'
  readonly TOKEN_FILE='/var/run/secrets/sandbox-gateway/token'
  readonly CA_FILE='/var/run/secrets/sandbox-gateway/ca.crt'
fi
readonly WORKSPACE_DIR='/workspace'

CHILD_PID=''
BLOCKING_RUN=''
KEEP_RUN="${MANAGED}"
OUTPUT_FILE=''
OUTPUT_TMP=''

# NOTE: a closed stdout or stderr must fail the write instead of killing the shell before cleanup.
trap '' PIPE

die() {
  printf 'sandbox-run: %s\n' "$1" >&2 || true
  exit "${2:-1}"
}

usage() {
  printf 'Usage:\n' >&2
  printf '  sandbox-run TOOL INPUT OUTPUT\n' >&2
  printf '  sandbox-run --detach TOOL [INPUT]\n' >&2
  printf '  sandbox-run TOOL <INPUT >OUTPUT\n' >&2
  printf '  sandbox-run --list\n' >&2
  printf '  sandbox-run runs (managed workspaces only)\n' >&2
  printf '  sandbox-run output NAME [OUTPUT]\n' >&2
  printf '  sandbox-run <status|delete> NAME\n' >&2
  printf 'File paths must be under %s (existing regular input, new output).\n' "${WORKSPACE_DIR}" >&2
  exit "${1:-0}"
}

check_name() {
  case "$1:$2" in
    tool: | tool:run | tool:-* | tool:*- | tool:*[!a-z0-9-]*) ;;
    tool:*) [ "${#2}" -le 55 ] && return 0 ;;
    run:run- | run:run--* | run:*- | run:run-*[!a-z0-9-]*) ;;
    run:run-*) [ "${#2}" -le 63 ] && return 0 ;;
  esac
  die "invalid $1 name \"$2\""
}

workspace_path() {
  # NOTE: the trailing x keeps command substitution from stripping newlines that belong to the name.
  workspace_path_target=$(realpath -- "$1" && printf x) || exit 1
  workspace_path_target="${workspace_path_target%?x}"
  case "${workspace_path_target}" in
    "${WORKSPACE_DIR}"/*) ;;
    *) die "path must be under ${WORKSPACE_DIR}: $1" ;;
  esac
}

output_path() {
  case "$1" in
    '' | */) die "invalid output path: $1" ;;
  esac
  if [ -e "$1" ] || [ -L "$1" ]; then
    die "output path already exists: $1"
  fi
  workspace_path "$1"
  OUTPUT_FILE="${workspace_path_target}"
  [ -d "${OUTPUT_FILE%/*}" ] && [ -w "${OUTPUT_FILE%/*}" ] || die "invalid output directory: $1"
}

api() {
  api_method="$1"
  api_path="$2"
  shift 2
  [ "${api_method}" != DELETE ] || set -- "$@" --retry 5 --retry-connrefused --retry-max-time 30
  api_token=$(cat "${TOKEN_FILE}") || exit 1
  [ -n "${api_token}" ] || die 'empty gateway token'
  exec curl -sS --noproxy '*' --proto =https --cacert "${CA_FILE}" --connect-timeout 5 \
    -X "${api_method}" -H @/dev/fd/3 "$@" "${GATEWAY_URL}${api_path}" 3<< EOF
Authorization: Bearer ${api_token}
EOF
}

request() (
  request_method="$1"
  request_path="$2"
  shift 2
  set -- --max-time 30 "$@"
  [ "${request_method}" != GET ] \
    || set -- --retry 5 --retry-connrefused --retry-max-time 30 "$@"
  request_tmp=$(mktemp)
  trap 'rm -f "${request_tmp}"' EXIT
  if request_code=$(api "${request_method}" "${request_path}" "$@" \
    --fail-with-body -o "${request_tmp}" -w '%{http_code}'); then
    cat "${request_tmp}"
  else
    request_status=$?
    [ "${request_status}" -ne 22 ] || cat "${request_tmp}" >&2 || true
    # NOTE: a repeated DELETE finds no run once an earlier one succeeded without its reply arriving.
    [ "${request_method}:${request_code}" = DELETE:404 ] || exit "${request_status}"
  fi
)

cleanup() {
  cleanup_status=$?
  set +e
  trap '' HUP INT TERM
  if [ -n "${CHILD_PID}" ]; then
    kill "${CHILD_PID}" 2> /dev/null || true
    wait "${CHILD_PID}" 2> /dev/null || true
  fi
  [ -z "${OUTPUT_TMP}" ] || rm -f -- "${OUTPUT_TMP}"
  [ -n "${BLOCKING_RUN}" ] || return 0
  if [ "${KEEP_RUN}" -eq 1 ]; then
    printf 'sandbox-run: %s was not deleted. Recover it with:\n' "${BLOCKING_RUN}" >&2
    printf '  sandbox-run status %s\n' "${BLOCKING_RUN}" >&2
    printf '  sandbox-run output %s OUTPUT\n' "${BLOCKING_RUN}" >&2
    printf '  sandbox-run delete %s\n' "${BLOCKING_RUN}" >&2
  elif ! request DELETE "/v1/runs/${BLOCKING_RUN}" --max-time 5 > /dev/null; then
    printf 'sandbox-run: could not delete %s\n' "${BLOCKING_RUN}" >&2
    [ "${cleanup_status}" -ne 0 ] || exit 1
  fi
}

trap_cleanup() {
  trap cleanup EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM
}

fetch_output() {
  fetch_output_run="$1"
  set -- --fail
  if [ -n "${OUTPUT_FILE}" ]; then
    OUTPUT_TMP=$(mktemp "${OUTPUT_FILE%/*}/.sandbox-run.XXXXXX")
    set -- --fail-with-body -o "${OUTPUT_TMP}" --retry 5 --retry-connrefused --retry-max-time 30
  fi
  api GET "/v1/runs/${fetch_output_run}/output" "$@" &
  CHILD_PID=$!
  wait "${CHILD_PID}" || {
    fetch_output_status=$?
    [ -z "${OUTPUT_TMP}" ] || [ "${fetch_output_status}" -ne 22 ] || cat "${OUTPUT_TMP}" >&2 || true
    die "output retrieval failed for ${fetch_output_run}" "${fetch_output_status}"
  }
  CHILD_PID=''
  if [ -n "${OUTPUT_FILE}" ]; then
    ln -T -- "${OUTPUT_TMP}" "${OUTPUT_FILE}"
  fi
}

detach=0
case "${1:-}" in
  -h | --help) usage 0 ;;
  --list)
    [ $# -eq 1 ] || usage 1
    # NOTE: MCP clients list tools at startup and time out if this waits for the gateway to return.
    request GET /v1/tools --retry 0 --max-time 5
    exit
    ;;
  runs)
    [ $# -eq 1 ] || usage 1
    [ "${MANAGED}" -eq 1 ] || die 'runs is only available in managed workspaces'
    request GET /v1/runs
    exit
    ;;
  status | delete)
    [ $# -eq 2 ] || usage 1
    check_name run "$2"
    if [ "$1" = status ]; then
      request GET "/v1/runs/$2"
    else
      request DELETE "/v1/runs/$2"
    fi
    exit
    ;;
  output)
    [ $# -eq 2 ] || [ $# -eq 3 ] || usage 1
    check_name run "$2"
    if [ $# -eq 2 ]; then
      api GET "/v1/runs/$2/output" --fail
    fi
    output_path "$3"
    trap_cleanup
    fetch_output "$2"
    exit 0
    ;;
  --detach)
    detach=1
    shift
    ;;
esac

case "${detach}:$#" in
  0:1 | 1:1 | 1:2 | 0:3) ;;
  *) usage 1 ;;
esac
check_name tool "$1"
input='-'
if [ $# -ge 2 ]; then
  workspace_path "$2"
  input="${workspace_path_target}"
  [ -f "${input}" ] && [ -r "${input}" ] || die "expected readable regular input file: $2"
  if [ $# -eq 3 ]; then
    output_path "$3"
  fi
fi

body=$(api POST "/v1/runs/$1" --fail-with-body -g -T "${input}" -H 'Content-Type: application/octet-stream') || {
  submit_status=$?
  [ -z "${body}" ] || printf '%s\n' "${body}" >&2 || true
  [ "${submit_status}" -ne 22 ] || exit 22
  if [ "${MANAGED}" -eq 1 ]; then
    die 'no reply to the submission; check "sandbox-run runs" before retrying' "${submit_status}"
  fi
  die 'no reply to the submission; the run may have started' "${submit_status}"
}
run=$(printf '%s' "${body}" | jq -r '.name // empty')
check_name run "${run}"
BLOCKING_RUN="${run}"
trap_cleanup
if [ "${detach}" -eq 1 ]; then
  KEEP_RUN=1
  printf '%s\n' "${run}"
  BLOCKING_RUN=''
  exit 0
fi

while :; do
  poll=$(request GET "/v1/runs/${run}") || {
    poll_status=$?
    KEEP_RUN=1
    die "status poll failed for ${run}" "${poll_status}"
  }
  state=$(printf '%s' "${poll}" | jq -r '
    if .phase == "Pending" or .phase == "Running" then "wait"
    elif .phase == "Succeeded" and (.exitCode // 0) == 0 then "ok"
    elif .phase == "Failed" or .phase == "Succeeded" then
      "phase=\(.phase) exitCode=\(.exitCode // "null")"
      + (if (.reason // "") != "" then " reason=\(.reason)" else "" end)
    else "bad" end') || state=bad
  case "${state}" in
    wait)
      sleep 1 &
      CHILD_PID=$!
      wait "${CHILD_PID}" || true
      CHILD_PID=''
      ;;
    ok)
      KEEP_RUN=1
      break
      ;;
    phase=*)
      KEEP_RUN=0
      die "run ${run} failed (${state})"
      ;;
    *)
      KEEP_RUN=1
      die "unexpected status for ${run}: ${poll}"
      ;;
  esac
done

fetch_output "${run}"
# NOTE: a workspace's redirected stdout can point to an ephemeral file or a disconnected SSH client.
if [ "${MANAGED}" -eq 0 ] || [ -n "${OUTPUT_FILE}" ]; then
  KEEP_RUN=0
fi
