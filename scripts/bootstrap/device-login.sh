# shellcheck shell=sh

readonly DEVICE_LOGIN_CA_CN='pandoks-device-login-ca'
readonly DEVICE_LOGIN_DIR="${HOME}/.aws/device-login"

DEVICE_LOGIN_TEMP_DIR=''

run_openssl() {
  if ! run_openssl_output=$(openssl "$@" 2>&1); then
    [ -n "${run_openssl_output}" ] && printf '%s\n' "${run_openssl_output}" >&2
    die "openssl $1 failed"
  fi
}

usage_device_login() {
  printf "%bUsage:%b %s device-login <subcommand>\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Set up IAM Roles Anywhere per-device AWS dev login (%s).\n\n" "${AWS_DEV_PROFILE}" >&2

  printf "%bSubcommands:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %bca init%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Create the private CA in ~/.aws/device-login (prompts for a key passphrase)\n\n" >&2

  printf "  %bissue%b <device-name>\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Issue a 1-year device certificate (macOS login keychain or Linux files)\n\n" >&2

  printf "  %bconfigure%b <device-name> [--trust-anchor-arn <arn> --profile-arn <arn> --role-arn <arn>]\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Configure [profile %s] in ~/.aws/config to use aws_signing_helper\n\n" "${AWS_DEV_PROFILE}" >&2

  printf "  %bverify%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Verify credentials with aws sts get-caller-identity\n\n" >&2

  exit "${1:-0}"
}

ensure_device_login_dir() {
  mkdir -p "${DEVICE_LOGIN_DIR}"
  chmod 700 "${DEVICE_LOGIN_DIR}"
}

validate_device_name() {
  validate_device_name_value=$1
  case "${validate_device_name_value}" in
    '' | ca | -* | .* | *[!A-Za-z0-9._-]*)
      die "Invalid device name '${validate_device_name_value}': use letters, digits, '.', '_', or '-' (cannot be 'ca' or start with '-' or '.')"
      ;;
  esac
}

verify_certificate_ca() {
  if verify_certificate_ca_output=$(openssl verify -trusted "$1" 2>&1); then
    return 0
  fi

  # NOTE: LibreSSL 3.3.6 lacks -no_check_time, so accept expiry as the sole verify error
  verify_certificate_ca_errors=$(printf '%s\n' "${verify_certificate_ca_output}" | grep '^error [0-9][0-9]* at ') || return 1
  ! printf '%s\n' "${verify_certificate_ca_errors}" | grep -qv '^error 10 at 0 depth lookup:'
}

find_device_identities() {
  find_device_identities_name=$1
  find_device_identities_keychain=$2
  find_device_identities_ca_certificate=$3

  find_device_identities_hashes=$(security find-identity "${find_device_identities_keychain}" 2> /dev/null \
    | sed -n 's/^[[:space:]]*[0-9]*)[[:space:]]*\([0-9A-Fa-f]\{40\}\)[[:space:]].*/\1/p')
  [ -n "${find_device_identities_hashes}" ] || return 0

  find_device_identities_hash=''
  find_device_identities_pem=''
  find_device_identities_in_certificate=0

  security find-certificate -a -c "${find_device_identities_name}" -Z -p "${find_device_identities_keychain}" 2> /dev/null \
    | while IFS= read -r find_device_identities_line; do
      case "${find_device_identities_line}" in
        'SHA-1 hash: '*)
          find_device_identities_hash="${find_device_identities_line#'SHA-1 hash: '}"
          ;;
        '-----BEGIN CERTIFICATE-----')
          find_device_identities_pem="${find_device_identities_line}"
          find_device_identities_in_certificate=1
          ;;
        '-----END CERTIFICATE-----')
          find_device_identities_pem="${find_device_identities_pem}
${find_device_identities_line}"
          find_device_identities_in_certificate=0

          printf '%s\n' "${find_device_identities_hashes}" | grep -iqx "${find_device_identities_hash}" || continue

          find_device_identities_subject=$(printf '%s\n' "${find_device_identities_pem}" \
            | openssl x509 -noout -subject -nameopt RFC2253 2> /dev/null \
            | sed -n 's/^subject=[[:space:]]*//p')
          [ "${find_device_identities_subject}" = "CN=${find_device_identities_name}" ] || continue
          if ! printf '%s\n' "${find_device_identities_pem}" | verify_certificate_ca "${find_device_identities_ca_certificate}"; then
            printf 'foreign %s\n' "${find_device_identities_hash}"
            continue
          fi

          if printf '%s\n' "${find_device_identities_pem}" | openssl x509 -checkend 0 -noout > /dev/null 2>&1; then
            printf 'valid %s\n' "${find_device_identities_hash}"
          else
            printf 'expired %s\n' "${find_device_identities_hash}"
          fi
          ;;
        *)
          if [ "${find_device_identities_in_certificate}" -eq 1 ]; then
            find_device_identities_pem="${find_device_identities_pem}
${find_device_identities_line}"
          fi
          ;;
      esac
    done
}

cmd_device_login_ca_init() {
  case "${1:-}" in
    -h | --help) usage_device_login 0 ;;
  esac
  if [ $# -ne 0 ]; then
    log_error "Unexpected argument for 'device-login ca init': $1"
    usage_device_login 1
  fi

  cmd_device_login_ca_init_key="${DEVICE_LOGIN_DIR}/ca.key"
  cmd_device_login_ca_init_certificate="${DEVICE_LOGIN_DIR}/ca.pem"

  print_banner "Device Login" "${AWS_DEV_PROFILE} · ${DEVICE_LOGIN_DIR}"
  print_section "Certificate Authority"

  if [ -f "${cmd_device_login_ca_init_certificate}" ]; then
    print_ok "Device login CA (${cmd_device_login_ca_init_certificate})"
  else
    [ ! -f "${cmd_device_login_ca_init_key}" ] \
      || die "CA key already exists without ${cmd_device_login_ca_init_certificate}: ${cmd_device_login_ca_init_key}"
    (: < /dev/tty) 2> /dev/null || die "'device-login ca init' needs a terminal for the CA key passphrase"

    ensure_device_login_dir
    DEVICE_LOGIN_TEMP_DIR=$(mktemp -d "${DEVICE_LOGIN_DIR}/.tmp.XXXXXX")

    # NOTE: explicit -config avoids OpenSSL 4 failing when its default openssl.cnf is absent
    cat > "${DEVICE_LOGIN_TEMP_DIR}/ca.cnf" << 'EOF'
[req]
distinguished_name = dn
[dn]
[v3_ca]
basicConstraints = critical, CA:TRUE
keyUsage = critical, keyCertSign, cRLSign
subjectKeyIdentifier = hash
EOF

    run_openssl genrsa -aes256 -out "${DEVICE_LOGIN_TEMP_DIR}/ca.key" 4096
    run_openssl req -new -x509 \
      -key "${DEVICE_LOGIN_TEMP_DIR}/ca.key" \
      -sha256 \
      -days 3650 \
      -subj "/CN=${DEVICE_LOGIN_CA_CN}" \
      -config "${DEVICE_LOGIN_TEMP_DIR}/ca.cnf" \
      -extensions v3_ca \
      -out "${DEVICE_LOGIN_TEMP_DIR}/ca.pem"
    mv "${DEVICE_LOGIN_TEMP_DIR}/ca.key" "${cmd_device_login_ca_init_key}"
    mv "${DEVICE_LOGIN_TEMP_DIR}/ca.pem" "${cmd_device_login_ca_init_certificate}"

    print_added "Device login CA (${cmd_device_login_ca_init_certificate})"
  fi

  printf "%b│%b  CA key: %s (passphrase-protected; move offline after issuing device certificates)\n" "${DIM}" "${NORMAL}" "${cmd_device_login_ca_init_key}"
  printf "%b│%b\n" "${DIM}" "${NORMAL}"
  printf "%b│%b  %bStore the CA certificate in Pulumi%b\n" "${DIM}" "${NORMAL}" "${BOLD}" "${NORMAL}"
  printf "%b│%b  %bpulumi config set --raw --stack dev DeviceLoginCaCertificate < %s%b\n" "${DIM}" "${NORMAL}" "${CYAN}" "${cmd_device_login_ca_init_certificate}" "${NORMAL}"
}

cmd_device_login_issue() {
  if [ $# -eq 0 ]; then
    log_error "Missing <device-name> for 'device-login issue'"
    usage_device_login 1
  fi
  case "$1" in
    -h | --help) usage_device_login 0 ;;
  esac
  if [ $# -ne 1 ]; then
    log_error "Unexpected argument for 'device-login issue': $2"
    usage_device_login 1
  fi

  cmd_device_login_issue_name=$1
  validate_device_name "${cmd_device_login_issue_name}"

  print_banner "Device Login" "${AWS_DEV_PROFILE} · ${DEVICE_LOGIN_DIR}"
  print_section "Device Certificate"

  cmd_device_login_issue_ca_key="${DEVICE_LOGIN_DIR}/ca.key"
  cmd_device_login_issue_ca_certificate="${DEVICE_LOGIN_DIR}/ca.pem"
  cmd_device_login_issue_certificate="${DEVICE_LOGIN_DIR}/${cmd_device_login_issue_name}.pem"
  cmd_device_login_issue_key="${DEVICE_LOGIN_DIR}/${cmd_device_login_issue_name}.key"
  cmd_device_login_issue_os=$(uname -s)
  cmd_device_login_issue_expired=''

  [ -f "${cmd_device_login_issue_ca_certificate}" ] \
    || die "Missing CA certificate: ${cmd_device_login_issue_ca_certificate} (run 'pnpm bootstrap device-login ca init')"

  if [ "${cmd_device_login_issue_os}" = "Darwin" ]; then
    cmd_device_login_issue_keychain=$(security login-keychain 2> /dev/null | sed 's/^[[:space:]]*"//;s/"[[:space:]]*$//')
    [ -n "${cmd_device_login_issue_keychain}" ] || die "Could not locate macOS login keychain"

    cmd_device_login_issue_identities=$(find_device_identities "${cmd_device_login_issue_name}" "${cmd_device_login_issue_keychain}" "${cmd_device_login_issue_ca_certificate}")
    cmd_device_login_issue_foreign=$(printf '%s\n' "${cmd_device_login_issue_identities}" | sed -n 's/^foreign //p' | tr '\n' ' ')
    [ -z "${cmd_device_login_issue_foreign}" ] \
      || die "Login keychain has CN=${cmd_device_login_issue_name} identities from another CA, which aws_signing_helper cannot tell apart; delete each with 'security delete-identity -Z <hash>' or use another device name: ${cmd_device_login_issue_foreign}"
    if printf '%s\n' "${cmd_device_login_issue_identities}" | grep -q '^valid '; then
      print_ok "Device certificate ${cmd_device_login_issue_name} (login keychain)"
      return 0
    fi
    cmd_device_login_issue_expired=$(printf '%s\n' "${cmd_device_login_issue_identities}" | sed -n 's/^expired //p')
  else
    if [ -f "${cmd_device_login_issue_certificate}" ] \
      && [ -f "${cmd_device_login_issue_key}" ] \
      && verify_certificate_ca "${cmd_device_login_issue_ca_certificate}" < "${cmd_device_login_issue_certificate}" \
      && openssl x509 -checkend 0 -noout -in "${cmd_device_login_issue_certificate}" > /dev/null 2>&1; then
      print_ok "Device certificate ${cmd_device_login_issue_name} (${cmd_device_login_issue_certificate})"
      return 0
    fi
  fi

  [ -f "${cmd_device_login_issue_ca_key}" ] \
    || die "Missing CA private key: ${cmd_device_login_issue_ca_key} (copy your offline CA key back to issue or renew)"
  (: < /dev/tty) 2> /dev/null || die "'device-login issue' needs a terminal for the CA key passphrase"

  ensure_device_login_dir
  DEVICE_LOGIN_TEMP_DIR=$(mktemp -d "${DEVICE_LOGIN_DIR}/.tmp.XXXXXX")

  cat > "${DEVICE_LOGIN_TEMP_DIR}/device.cnf" << 'EOF'
[req]
distinguished_name = dn
[dn]
[v3_device]
basicConstraints = CA:FALSE
keyUsage = critical, digitalSignature
extendedKeyUsage = clientAuth
subjectKeyIdentifier = hash
authorityKeyIdentifier = keyid:always
EOF

  run_openssl genrsa -out "${DEVICE_LOGIN_TEMP_DIR}/device.key" 2048
  run_openssl req -new \
    -key "${DEVICE_LOGIN_TEMP_DIR}/device.key" \
    -subj "/CN=${cmd_device_login_issue_name}" \
    -config "${DEVICE_LOGIN_TEMP_DIR}/device.cnf" \
    -out "${DEVICE_LOGIN_TEMP_DIR}/device.csr"
  run_openssl x509 -req \
    -in "${DEVICE_LOGIN_TEMP_DIR}/device.csr" \
    -CA "${cmd_device_login_issue_ca_certificate}" \
    -CAkey "${cmd_device_login_issue_ca_key}" \
    -CAcreateserial \
    -CAserial "${DEVICE_LOGIN_DIR}/ca.srl" \
    -days 365 \
    -sha256 \
    -extfile "${DEVICE_LOGIN_TEMP_DIR}/device.cnf" \
    -extensions v3_device \
    -out "${DEVICE_LOGIN_TEMP_DIR}/device.pem"

  if [ "${cmd_device_login_issue_os}" = "Darwin" ]; then
    # NOTE: macOS security import rejects an empty pkcs12 passphrase
    set -- pkcs12 -export \
      -inkey "${DEVICE_LOGIN_TEMP_DIR}/device.key" \
      -in "${DEVICE_LOGIN_TEMP_DIR}/device.pem" \
      -out "${DEVICE_LOGIN_TEMP_DIR}/device.p12" \
      -passout pass:device-login
    # NOTE: LibreSSL defaults to legacy PBE and rejects -legacy; OpenSSL 3/4 needs it
    if openssl pkcs12 -help 2>&1 | grep -q -- '-legacy'; then
      set -- "$@" -legacy
    fi
    run_openssl "$@"

    if [ -n "${cmd_device_login_issue_expired}" ]; then
      while IFS= read -r cmd_device_login_issue_hash; do
        security delete-identity -Z "${cmd_device_login_issue_hash}" "${cmd_device_login_issue_keychain}" > /dev/null
      done << EOF
${cmd_device_login_issue_expired}
EOF
    fi

    security import "${DEVICE_LOGIN_TEMP_DIR}/device.p12" -k "${cmd_device_login_issue_keychain}" -f pkcs12 -x -P device-login > /dev/null

    print_added "Device certificate ${cmd_device_login_issue_name} (login keychain)"
  else
    mv "${DEVICE_LOGIN_TEMP_DIR}/device.key" "${cmd_device_login_issue_key}"
    mv "${DEVICE_LOGIN_TEMP_DIR}/device.pem" "${cmd_device_login_issue_certificate}"
    print_added "Device certificate ${cmd_device_login_issue_name} (${cmd_device_login_issue_certificate})"
  fi
}

cmd_device_login_configure() {
  if [ $# -eq 0 ]; then
    log_error "Missing <device-name> for 'device-login configure'"
    usage_device_login 1
  fi
  case "$1" in
    -h | --help) usage_device_login 0 ;;
  esac

  cmd_device_login_configure_name=$1
  shift
  validate_device_name "${cmd_device_login_configure_name}"

  cmd_device_login_configure_trust_anchor_arn=''
  cmd_device_login_configure_profile_arn=''
  cmd_device_login_configure_role_arn=''

  while [ $# -gt 0 ]; do
    case "$1" in
      --trust-anchor-arn)
        [ $# -ge 2 ] && [ -n "$2" ] || die "Missing value for --trust-anchor-arn"
        cmd_device_login_configure_trust_anchor_arn=$2
        shift 2
        ;;
      --profile-arn)
        [ $# -ge 2 ] && [ -n "$2" ] || die "Missing value for --profile-arn"
        cmd_device_login_configure_profile_arn=$2
        shift 2
        ;;
      --role-arn)
        [ $# -ge 2 ] && [ -n "$2" ] || die "Missing value for --role-arn"
        cmd_device_login_configure_role_arn=$2
        shift 2
        ;;
      -h | --help) usage_device_login 0 ;;
      *)
        log_error "Unexpected argument for 'device-login configure': $1"
        usage_device_login 1
        ;;
    esac
  done

  if [ -n "${cmd_device_login_configure_trust_anchor_arn}" ] \
    || [ -n "${cmd_device_login_configure_profile_arn}" ] \
    || [ -n "${cmd_device_login_configure_role_arn}" ]; then
    if [ -z "${cmd_device_login_configure_trust_anchor_arn}" ] \
      || [ -z "${cmd_device_login_configure_profile_arn}" ] \
      || [ -z "${cmd_device_login_configure_role_arn}" ]; then
      die "Pass all three of --trust-anchor-arn, --profile-arn, and --role-arn, or none"
    fi
  fi

  print_banner "Device Login" "${AWS_DEV_PROFILE} · ${DEVICE_LOGIN_DIR}"
  print_section "AWS Profile"

  command -v aws_signing_helper > /dev/null 2>&1 \
    || die "aws_signing_helper is not on PATH: https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html"

  if [ -z "${cmd_device_login_configure_trust_anchor_arn}" ]; then
    cmd_device_login_configure_outputs=$(pulumi -C "${REPO_ROOT}" stack output --stack dev --json) \
      || die "Could not read Pulumi dev stack outputs; deploy the dev stack first or pass --trust-anchor-arn, --profile-arn, and --role-arn"
    cmd_device_login_configure_trust_anchor_arn=$(printf '%s\n' "${cmd_device_login_configure_outputs}" | jq -r '.DeviceLoginTrustAnchorArn // empty')
    cmd_device_login_configure_profile_arn=$(printf '%s\n' "${cmd_device_login_configure_outputs}" | jq -r '.DeviceLoginProfileArn // empty')
    cmd_device_login_configure_role_arn=$(printf '%s\n' "${cmd_device_login_configure_outputs}" | jq -r '.DeviceLoginRoleArn // empty')
    if [ -z "${cmd_device_login_configure_trust_anchor_arn}" ] \
      || [ -z "${cmd_device_login_configure_profile_arn}" ] \
      || [ -z "${cmd_device_login_configure_role_arn}" ]; then
      die "Missing DeviceLogin* outputs on Pulumi dev stack; deploy the dev stack first or pass --trust-anchor-arn, --profile-arn, and --role-arn"
    fi
  fi

  cd "${REPO_ROOT}" || exit 1
  read_pulumi_config

  if [ "$(uname -s)" = "Darwin" ]; then
    cmd_device_login_configure_certificate_source="--cert-selector \"Key=x509Subject,Value=CN=${cmd_device_login_configure_name}\""
  else
    cmd_device_login_configure_certificate_source="--certificate \"${DEVICE_LOGIN_DIR}/${cmd_device_login_configure_name}.pem\" --private-key \"${DEVICE_LOGIN_DIR}/${cmd_device_login_configure_name}.key\""
  fi
  cmd_device_login_configure_credential_process="aws_signing_helper credential-process ${cmd_device_login_configure_certificate_source} --trust-anchor-arn ${cmd_device_login_configure_trust_anchor_arn} --profile-arn ${cmd_device_login_configure_profile_arn} --role-arn ${cmd_device_login_configure_role_arn}"

  cmd_device_login_configure_file="${AWS_CONFIG_FILE:-${HOME}/.aws/config}"
  DEVICE_LOGIN_TEMP_DIR=$(mktemp -d)
  cmd_device_login_configure_temp_file="${DEVICE_LOGIN_TEMP_DIR}/config"
  if [ -f "${cmd_device_login_configure_file}" ]; then
    awk -v header="[profile ${AWS_DEV_PROFILE}]" '
      /^\[/ { line = $0; sub(/[[:space:]]+$/, "", line); in_target = (line == header) }
      in_target && /^[[:space:]]*sso_[a-z_]+[[:space:]]*=/ { next }
      { print }
    ' "${cmd_device_login_configure_file}" > "${cmd_device_login_configure_temp_file}"
  fi

  AWS_CONFIG_FILE="${cmd_device_login_configure_temp_file}" aws configure set "profile.${AWS_DEV_PROFILE}.region" "${PULUMI_AWS_REGION}"
  AWS_CONFIG_FILE="${cmd_device_login_configure_temp_file}" aws configure set "profile.${AWS_DEV_PROFILE}.credential_process" "${cmd_device_login_configure_credential_process}"

  if [ -f "${cmd_device_login_configure_file}" ] && cmp -s "${cmd_device_login_configure_file}" "${cmd_device_login_configure_temp_file}"; then
    print_ok "AWS profile ${AWS_DEV_PROFILE} (${cmd_device_login_configure_file})"
    return 0
  fi

  mkdir -p "$(dirname "${cmd_device_login_configure_file}")"
  cmd_device_login_configure_backup=''
  if [ -f "${cmd_device_login_configure_file}" ]; then
    cmd_device_login_configure_backup="${cmd_device_login_configure_file}.backup.$(date +%Y%m%d%H%M%S)"
    cp -p "${cmd_device_login_configure_file}" "${cmd_device_login_configure_backup}"
  fi

  cat "${cmd_device_login_configure_temp_file}" > "${cmd_device_login_configure_file}"

  print_added "AWS profile ${AWS_DEV_PROFILE} (${cmd_device_login_configure_file})"
  if [ -n "${cmd_device_login_configure_backup}" ]; then
    printf "%b│%b  Backup: %s\n" "${DIM}" "${NORMAL}" "${cmd_device_login_configure_backup}"
  fi
}

cmd_device_login_verify() {
  case "${1:-}" in
    -h | --help) usage_device_login 0 ;;
  esac
  if [ $# -ne 0 ]; then
    log_error "Unexpected argument for 'device-login verify': $1"
    usage_device_login 1
  fi

  print_banner "Device Login" "${AWS_DEV_PROFILE} · ${DEVICE_LOGIN_DIR}"
  print_section "Verify"

  cmd_device_login_verify_account_id=$(cd "${REPO_ROOT}" && read_pulumi_allowed_account_id dev)
  cmd_device_login_verify_arn=$(aws sts get-caller-identity --profile "${AWS_DEV_PROFILE}" --query Arn --output text) \
    || die "AWS device login verification failed for profile '${AWS_DEV_PROFILE}'"

  case "${cmd_device_login_verify_arn}" in
    "arn:aws:sts::${cmd_device_login_verify_account_id}:assumed-role/device-login/"*)
      print_ok "AWS device login (${cmd_device_login_verify_arn})"
      ;;
    *)
      die "Profile '${AWS_DEV_PROFILE}' resolved to ${cmd_device_login_verify_arn}, not the device-login role in account ${cmd_device_login_verify_account_id} (run 'pnpm bootstrap device-login configure <device-name>')"
      ;;
  esac
}

cmd_device_login() {
  umask 077
  trap '[ -z "${DEVICE_LOGIN_TEMP_DIR}" ] || rm -rf "${DEVICE_LOGIN_TEMP_DIR}"' EXIT
  trap 'exit 130' HUP INT TERM

  [ $# -ge 1 ] || {
    log_error "Missing subcommand for 'device-login'"
    usage_device_login 1
  }

  cmd_device_login_subcommand=$1
  shift

  case "${cmd_device_login_subcommand}" in
    ca)
      [ $# -ge 1 ] || {
        log_error "Missing subcommand for 'device-login ca'"
        usage_device_login 1
      }
      cmd_device_login_ca_subcommand=$1
      shift
      case "${cmd_device_login_ca_subcommand}" in
        init)
          cmd_device_login_ca_init "$@"
          print_footer "Device login CA ready"
          ;;
        -h | --help | help) usage_device_login 0 ;;
        *)
          log_error "Unknown 'device-login ca' subcommand '${cmd_device_login_ca_subcommand}'"
          usage_device_login 1
          ;;
      esac
      ;;
    issue)
      cmd_device_login_issue "$@"
      print_footer "Device certificate ready"
      ;;
    configure)
      cmd_device_login_configure "$@"
      print_footer "AWS profile ready"
      ;;
    verify)
      cmd_device_login_verify "$@"
      print_footer "Device login verified"
      ;;
    -h | --help | help) usage_device_login 0 ;;
    *)
      log_error "Unknown 'device-login' subcommand '${cmd_device_login_subcommand}'"
      usage_device_login 1
      ;;
  esac
}
