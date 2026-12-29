#!/bin/sh

set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname "$0")" && pwd)"
REPO_ROOT="${SCRIPT_DIR}/../.."
readonly SCRIPT_DIR
readonly REPO_ROOT

. "${REPO_ROOT}/scripts/lib/font.sh"
. "${REPO_ROOT}/scripts/lib/log.sh"
. "${REPO_ROOT}/scripts/lib/template.sh"
. "${REPO_ROOT}/scripts/lib/kubernetes.sh"
. "${SCRIPT_DIR}/usage.sh"
. "${SCRIPT_DIR}/k3d.sh"
. "${SCRIPT_DIR}/deploy.sh"

cmd_scale() {
  case "${1:-}" in
    help | --help | -h) usage ;;
    dev) [ $# -eq 1 ] || die "Unexpected argument for scale dev: $2" ;;
    *) die "Usage: $0 scale dev" ;;
  esac

  for cmd_scale_pass in 1 2; do
    pulumi up --refresh --run-program --stack dev
    cmd_scale_pending=$(sh "${SCRIPT_DIR}/pending-retirements.sh" dev "${cmd_scale_pass}")
    [ "${cmd_scale_pending}" -eq 0 ] && return 0
  done
}

main() {
  [ $# -ge 1 ] || usage 1
  cmd="$1"
  shift

  case "${cmd}" in
    k3d) cmd_k3d "$@" ;;
    deploy) cmd_deploy "$@" ;;
    scale) cmd_scale "$@" ;;
    help | --help | -h) usage ;;
    *)
      log_error "Unknown command '${cmd}'"
      usage 1
      ;;
  esac
}

main "$@"
