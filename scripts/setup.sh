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
. "${REPO_ROOT}/scripts/lib/aws.sh"
. "${REPO_ROOT}/scripts/lib/device.sh"

usage() {
  printf "%bUsage:%b %s [--device [<device-name>] [--trust-anchor-arn <arn> --profile-arn <arn> --role-arn <arn>]]\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Sets up this machine for development: installs mise tools and pnpm\n" >&2
  printf "dependencies, signs into AWS SSO, configures the Pulumi state profile,\n" >&2
  printf "and verifies Pulumi state access.\n\n" >&2

  printf "%bOptions:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %b--device%b [<device-name>]\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Always-on hosts: instead of SSO, issue this device's 1-year certificate\n" >&2
  printf "      (macOS login keychain or Linux files), configure AWS profile <device-name>\n" >&2
  printf "      (prompts with saved mise.local.toml profile or '%s' when omitted),\n" "${DEVICE_LOGIN_DEFAULT_NAME}" >&2
  printf "      and set it in mise.local.toml\n\n" >&2
  printf "  %b--trust-anchor-arn%b <arn> %b--profile-arn%b <arn> %b--role-arn%b <arn>\n" "${GREEN}" "${NORMAL}" "${GREEN}" "${NORMAL}" "${GREEN}" "${NORMAL}" >&2
  printf "      DeviceLogin*Arn outputs of the dev stack, for a device that cannot read them yet\n\n" >&2

  exit "${1:-0}"
}

ensure_mise_tools() {
  command -v mise > /dev/null 2>&1 || die "mise is required: https://mise.jdx.dev/installing-mise.html"
  mise trust --quiet "${REPO_ROOT}/mise.toml"

  ensure_mise_tools_missing=$(mise ls --missing --no-header)
  if [ -z "${ensure_mise_tools_missing}" ]; then
    print_ok "mise tools"
  else
    ensure_mise_tools_log=$(mktemp)
    if ! mise install --yes > "${ensure_mise_tools_log}" 2>&1; then
      cat "${ensure_mise_tools_log}" >&2
      rm -f "${ensure_mise_tools_log}"
      die "mise install failed"
    fi
    rm -f "${ensure_mise_tools_log}"
    print_added "mise tools"
  fi

  # NOTE: activate mise in this shell so ./scripts/setup.sh works before shell integration
  ensure_mise_tools_env=$(mise env -s bash)
  eval "${ensure_mise_tools_env}"
}

ensure_pnpm_dependencies() {
  ensure_pnpm_dependencies_had_modules=0
  [ -d "${REPO_ROOT}/node_modules" ] && ensure_pnpm_dependencies_had_modules=1

  ensure_pnpm_dependencies_log=$(mktemp)
  if ! pnpm install > "${ensure_pnpm_dependencies_log}" 2>&1; then
    cat "${ensure_pnpm_dependencies_log}" >&2
    rm -f "${ensure_pnpm_dependencies_log}"
    die "pnpm install failed"
  fi
  rm -f "${ensure_pnpm_dependencies_log}"

  if [ "${ensure_pnpm_dependencies_had_modules}" -eq 1 ]; then
    print_ok "pnpm dependencies"
  else
    print_added "pnpm dependencies"
  fi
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
  cleanup_device_login
  remove_device_login_temp_dir
  for cleanup_on_exit_file in "${ensure_mise_tools_log:-}" "${ensure_pnpm_dependencies_log:-}" "${verify_pulumi_state_log:-}"; do
    if [ -n "${cleanup_on_exit_file}" ]; then
      rm -f "${cleanup_on_exit_file}"
    fi
  done
}

main() {
  main_device_login=0
  main_device_name=''
  main_trust_anchor_arn=''
  main_profile_arn=''
  main_role_arn=''

  while [ $# -gt 0 ]; do
    case "$1" in
      --device)
        main_device_login=1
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
      --trust-anchor-arn)
        [ $# -ge 2 ] && [ -n "$2" ] || die "Missing value for --trust-anchor-arn"
        main_trust_anchor_arn=$2
        shift 2
        ;;
      --profile-arn)
        [ $# -ge 2 ] && [ -n "$2" ] || die "Missing value for --profile-arn"
        main_profile_arn=$2
        shift 2
        ;;
      --role-arn)
        [ $# -ge 2 ] && [ -n "$2" ] || die "Missing value for --role-arn"
        main_role_arn=$2
        shift 2
        ;;
      -h | --help)
        usage
        ;;
      *)
        die "Unknown argument: $1"
        ;;
    esac
  done

  if [ -n "${main_trust_anchor_arn}${main_profile_arn}${main_role_arn}" ]; then
    [ "${main_device_login}" -eq 1 ] || die "--trust-anchor-arn, --profile-arn, and --role-arn need --device"
    [ -n "${main_trust_anchor_arn}" ] && [ -n "${main_profile_arn}" ] && [ -n "${main_role_arn}" ] \
      || die "Pass all three of --trust-anchor-arn, --profile-arn, and --role-arn, or none"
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
  if [ "${main_device_login}" -eq 1 ]; then
    umask 077
    if [ -z "${main_device_name}" ]; then
      main_device_name=$(prompt_device_name)
    fi
    ensure_device_certificate "${main_device_name}"
    ensure_device_login_profile "${main_device_name}" "${main_trust_anchor_arn}" "${main_profile_arn}" "${main_role_arn}"
    verify_device_login "${main_device_name}"
    ensure_mise_aws_profile "${main_device_name}"
    AWS_PROFILE="${main_device_name}"
    export AWS_PROFILE
  else
    case "${AWS_PROFILE:-}" in
      pandoks-production | pandoks-pulumi-state)
        die "AWS_PROFILE is '${AWS_PROFILE}'; unset it or switch to a dev/device profile to run setup"
        ;;
    esac
    ensure_aws_sso_profile "${AWS_PROFILE}" dev
    ensure_aws_login
  fi
  verify_aws_account dev
  ensure_pulumi_state_profile "${PULUMI_AWS_REGION}"
  verify_pulumi_state

  print_footer "Setup complete"
}

main "$@"
