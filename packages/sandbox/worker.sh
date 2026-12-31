#!/bin/sh

set -eu

readonly GATEWAY_URL='http://10.43.0.50:8081'
readonly TOKEN_FILE='/var/run/secrets/sandbox-gateway/token'
readonly RUN_INPUT='/workspace/input'
readonly RUN_OUTPUT='/workspace/output'
export RUN_INPUT RUN_OUTPUT

die() {
  printf 'sandbox-worker: %s\n' "$1" >&2
  exit "${2:-1}"
}

gateway_curl() {
  gateway_curl_token=$(cat "${TOKEN_FILE}")
  [ -n "${gateway_curl_token}" ] || die 'empty gateway token'

  curl -sS --fail-with-body --noproxy '*' --proto =http --connect-timeout 5 \
    --retry 5 --retry-connrefused --retry-max-time 30 \
    -H @/dev/fd/3 "$@" 3<< EOF
Authorization: Bearer ${gateway_curl_token}
EOF
}

[ $# -ge 1 ] || die 'missing command' 2

gateway_curl -o "${RUN_INPUT}" "${GATEWAY_URL}/input" || {
  input_status=$?
  [ "${input_status}" -ne 22 ] || cat "${RUN_INPUT}" >&2
  exit "${input_status}"
}
"$@"
if [ -L "${RUN_OUTPUT}" ] || [ ! -f "${RUN_OUTPUT}" ]; then
  die "expected regular file at ${RUN_OUTPUT}"
fi
gateway_curl -H 'Content-Type: application/octet-stream' -T "${RUN_OUTPUT}" "${GATEWAY_URL}/output"
