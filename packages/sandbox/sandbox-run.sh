#!/bin/sh

set -eu

if [ -d /etc/workspace ]; then
  readonly MANAGED=1
  readonly GATEWAY_URL='http://10.43.0.50:8082'
  readonly TOKEN_FILE='/etc/workspace/run_token'
else
  readonly MANAGED=0
  readonly GATEWAY_URL='http://10.43.0.50:8080'
  readonly TOKEN_FILE='/var/run/secrets/sandbox-gateway/token'
fi
readonly WORKSPACE_DIR='/workspace'

CHILD_PID=''
BLOCKING_RUN=''
KEEP_RUN="${MANAGED}"
OUTPUT_FILE=''
OUTPUT_TMP=''

die() {
  printf 'sandbox-run: %s\n' "$1" >&2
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
  workspace_path_target=$(realpath -- "$1") || exit 1
  case "${workspace_path_target}" in
    "${WORKSPACE_DIR}"/*) printf '%s\n' "${workspace_path_target}" ;;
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
  output_path_target=$(workspace_path "$1")
  [ -d "${output_path_target%/*}" ] && [ -w "${output_path_target%/*}" ] \
    || die "invalid output directory: $1"
  printf '%s\n' "${output_path_target}"
}

api() {
  api_method="$1"
  api_path="$2"
  shift 2
  [ "${api_method}" != DELETE ] || set -- "$@" --retry 5 --retry-connrefused --retry-max-time 30
  api_token=$(cat "${TOKEN_FILE}") || exit 1
  [ -n "${api_token}" ] || die 'empty gateway token'
  exec curl -sS --noproxy '*' --proto =http --connect-timeout 5 -X "${api_method}" \
    -H @/dev/fd/3 "$@" "${GATEWAY_URL}${api_path}" 3<< EOF
Authorization: Bearer ${api_token}
EOF
}

request() (
  [ "$1" = POST ] || set -- "$@" --max-time 30
  [ "$1" != GET ] \
    || set -- "$@" --retry 5 --retry-connrefused --retry-max-time 30
  request_tmp=$(mktemp)
  trap 'rm -f "${request_tmp}"' EXIT
  if (api "$@" --fail-with-body -o "${request_tmp}"); then
    cat "${request_tmp}"
  else
    request_status=$?
    [ "${request_status}" -ne 22 ] || cat "${request_tmp}" >&2
    exit "${request_status}"
  fi
)

cleanup() {
  cleanup_status=$?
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
  elif ! (api DELETE "/v1/runs/${BLOCKING_RUN}" --fail --max-time 5) > /dev/null; then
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
    set -- "$@" -o "${OUTPUT_TMP}" --retry 5 --retry-connrefused --retry-max-time 30
  fi
  api GET "/v1/runs/${fetch_output_run}/output" "$@" &
  CHILD_PID=$!
  wait "${CHILD_PID}" || die "output retrieval failed for ${fetch_output_run}" $?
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
    request GET /v1/tools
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
    OUTPUT_FILE=$(output_path "$3")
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
if [ $# -ge 2 ]; then
  input=$(workspace_path "$2")
  [ -f "${input}" ] || die "expected regular input file: $2"
  if [ $# -eq 3 ]; then
    OUTPUT_FILE=$(output_path "$3")
  fi
  exec < "${input}"
fi

body=$(request POST "/v1/runs/$1" -T - -H 'Content-Type: application/octet-stream') || {
  submit_status=$?
  if [ "${MANAGED}" -eq 1 ] && [ "${submit_status}" -ne 22 ]; then
    die 'no reply to the submission; check "sandbox-run runs" before retrying' "${submit_status}"
  fi
  exit "${submit_status}"
}
run=$(printf '%s' "${body}" | jq -r '.name // empty')
check_name run "${run}"
if [ "${detach}" -eq 1 ]; then
  printf '%s\n' "${run}"
  exit 0
fi

BLOCKING_RUN="${run}"
trap_cleanup

while :; do
  poll=$(request GET "/v1/runs/${run}") || die "status poll failed for ${run}" $?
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
    ok) break ;;
    phase=*)
      KEEP_RUN=0
      die "run ${run} failed (${state})"
      ;;
    *) die "unexpected status for ${run}: ${poll}" ;;
  esac
done

fetch_output "${run}"
# NOTE: redirected stdout can point to an ephemeral file or a disconnected SSH client.
if [ -n "${OUTPUT_FILE}" ]; then
  KEEP_RUN=0
fi
