#!/bin/sh
# shellcheck shell=sh

set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname "$0")" && pwd)"
REPO_ROOT="${SCRIPT_DIR}/.."
readonly SCRIPT_DIR
readonly REPO_ROOT

. "${REPO_ROOT}/scripts/lib/font.sh"
. "${REPO_ROOT}/scripts/lib/log.sh"
. "${REPO_ROOT}/scripts/lib/ui.sh"
. "${REPO_ROOT}/scripts/lib/tools.sh"
. "${REPO_ROOT}/scripts/lib/aws.sh"
. "${REPO_ROOT}/scripts/lib/device.sh"

readonly DEVICE_LOGIN_DEFAULT_DAYS=365

usage() {
  printf "%bUsage:%b %s [--device [<name>] [--days <1-%s>]]\n\n" "${BOLD}" "${NORMAL}" "$0" "${DEVICE_LOGIN_MAX_DAYS}" >&2
  printf "Sets up mise tools, pnpm deps, AWS login, and Pulumi state.\n\n" >&2

  printf "%bOptions:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %b--device%b [<name>]  Enroll or renew always-on dev host (default: %s; renews on rerun if <30d left)\n" "${GREEN}" "${NORMAL}" "${DEVICE_LOGIN_DEFAULT_NAME}" >&2
  printf "  %b--days%b <1-%s>    Certificate lifetime in days (default: %s; forces reissue when set)\n\n" "${GREEN}" "${NORMAL}" "${DEVICE_LOGIN_MAX_DAYS}" "${DEVICE_LOGIN_DEFAULT_DAYS}" >&2

  exit "${1:-0}"
}

verify_pulumi_state() {
  verify_pulumi_state_log=$(mktemp)
  if ! pulumi stack ls > "${verify_pulumi_state_log}" 2>&1; then
    cat "${verify_pulumi_state_log}" >&2
    rm -f "${verify_pulumi_state_log}"
    die "Could not access Pulumi state bucket ${PULUMI_BUCKET}"
  fi
  rm -f "${verify_pulumi_state_log}"
  print_ok "Pulumi state (${PULUMI_BUCKET})"
}

cleanup_on_exit() {
  logout_device_login_sso best-effort
  cleanup_device_login
  remove_device_login_temp_dir
  for cleanup_on_exit_file in "${ensure_mise_tools_log:-}" "${ensure_pnpm_dependencies_log:-}" "${verify_pulumi_state_log:-}"; do
    if [ -n "${cleanup_on_exit_file}" ]; then
      rm -f "${cleanup_on_exit_file}"
    fi
  done
}

main() {
  main_device_login=false
  main_device_name=''
  main_device_days="${DEVICE_LOGIN_DEFAULT_DAYS}"
  main_device_force_reissue=false

  while [ $# -gt 0 ]; do
    case "$1" in
      --device)
        main_device_login=true
        if [ $# -ge 2 ]; then
          case "$2" in
            -*)
              shift
              ;;
            *)
              validate_device_name "$2"
              main_device_name=$2
              shift 2
              ;;
          esac
        else
          shift
        fi
        ;;
      --device=*)
        main_device_login=true
        main_device_name=${1#--device=}
        validate_device_name "${main_device_name}"
        shift
        ;;
      --days)
        [ $# -ge 2 ] || die "--days requires a value (1-${DEVICE_LOGIN_MAX_DAYS})"
        validate_device_days "$2"
        main_device_days=$2
        main_device_force_reissue=true
        shift 2
        ;;
      --days=*)
        main_device_days=${1#--days=}
        validate_device_days "${main_device_days}"
        main_device_force_reissue=true
        shift
        ;;
      -h | --help)
        usage
        ;;
      *)
        die "Unknown argument: $1"
        ;;
    esac
  done

  if [ "${main_device_force_reissue}" = true ] && [ "${main_device_login}" != true ]; then
    die "--days requires --device"
  fi

  trap 'cleanup_on_exit' EXIT
  trap 'exit 130' HUP INT TERM
  cd "${REPO_ROOT}"

  read_pulumi_config
  print_banner "Dev Setup" "${PULUMI_AWS_REGION} · ${PULUMI_BUCKET}"

  print_section "Toolchain & Dependencies"
  ensure_mise_tools
  ensure_pnpm_dependencies

  print_section "AWS & Pulumi"
  case "${AWS_PROFILE:-}" in
    pandoks-pulumi-state)
      die "AWS_PROFILE is '${AWS_PROFILE}'; unset it or switch to a dev/device profile to run setup"
      ;;
  esac
  if [ "${main_device_login}" = true ]; then
    umask 077
    command -v aws_signing_helper > /dev/null 2>&1 \
      || die "aws_signing_helper v1.8.0+ is not on PATH: https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html"
    if [ "${AWS_PROFILE:-pandoks-dev}" = 'pandoks-dev' ]; then
      DEVICE_LOGIN_SSO_USED=true
      ensure_aws_login
    elif aws sts get-caller-identity > /dev/null 2>&1; then
      print_ok "AWS login"
    else
      DEVICE_LOGIN_SSO_USED=true
      AWS_PROFILE='pandoks-dev'
      export AWS_PROFILE
      ensure_aws_login
    fi
    verify_aws_account dev
    if [ -z "${main_device_name}" ]; then
      main_device_name=$(prompt_device_name)
    fi
    main_device_outputs=$(read_device_login_outputs)
    main_device_names=$(read_device_login_allowlist "${main_device_name}" "${main_device_outputs}")
    ensure_device_certificate "${main_device_name}" "${main_device_days}" "${main_device_force_reissue}"
    ensure_device_allowlisted "${main_device_name}" "${main_device_outputs}" "${main_device_names}"
    ensure_device_login_profile "${main_device_name}" "${main_device_outputs}"
    verify_device_login "${main_device_name}" "${main_device_outputs}"
    ensure_device_login_default_profile "${main_device_name}"
    logout_device_login_sso
    AWS_PROFILE="${main_device_name}"
    export AWS_PROFILE
  else
    if [ "${AWS_PROFILE:-pandoks-dev}" = 'pandoks-dev' ]; then
      ensure_aws_login
    elif aws sts get-caller-identity > /dev/null 2>&1; then
      print_ok "AWS login"
    elif main_saved_device_profile=$(read_saved_device_profile) \
      && [ -n "${main_saved_device_profile}" ] \
      && [ "${AWS_PROFILE:-}" = "${main_saved_device_profile}" ]; then
      die "Device login profile '${AWS_PROFILE}' failed; run './scripts/setup.sh --device ${AWS_PROFILE}' to renew or delete '${DEVICE_LOGIN_PROFILE_FILE}' to use SSO"
    else
      ensure_aws_login
    fi
    verify_aws_account dev
  fi
  verify_pulumi_state

  print_footer "Setup complete"
}

main "$@"
