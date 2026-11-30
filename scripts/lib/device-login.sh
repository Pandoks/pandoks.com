# shellcheck shell=sh

readonly DEVICE_LOGIN_CA_CN='pandoks-device-login-ca'
readonly DEVICE_LOGIN_DIR="${HOME}/.aws/device-login"
readonly DEVICE_LOGIN_DEFAULT_NAME='pandoks-host'

DEVICE_LOGIN_TEMP_DIR=''

run_openssl() {
  if ! run_openssl_output=$(openssl "$@" 2>&1); then
    [ -n "${run_openssl_output}" ] && printf '%s\n' "${run_openssl_output}" >&2
    die "openssl $1 failed"
  fi
}

remove_device_login_temp_dir() {
  if [ -n "${DEVICE_LOGIN_TEMP_DIR}" ]; then
    rm -rf "${DEVICE_LOGIN_TEMP_DIR}"
    DEVICE_LOGIN_TEMP_DIR=''
  fi
}

ensure_device_login_dir() {
  mkdir -p "${DEVICE_LOGIN_DIR}"
  chmod 700 "${DEVICE_LOGIN_DIR}"
}

validate_device_name() {
  validate_device_name_value=$1
  if ! (
    LC_ALL=C
    case "${validate_device_name_value}" in
      '' | ca | default | pandoks-dev | pandoks-production | pandoks-pulumi-state | -* | .* | *[!A-Za-z0-9._-]*)
        exit 1
        ;;
    esac
  ) then
    die "Invalid device name '${validate_device_name_value}': use ASCII letters, digits, '.', '_', or '-' (cannot be 'ca', 'default', 'pandoks-dev', 'pandoks-production', 'pandoks-pulumi-state', or start with '-' or '.')"
  fi
  [ "${#validate_device_name_value}" -le 64 ] \
    || die "Invalid device name '${validate_device_name_value}': must be at most 64 characters (X.509 CN limit)"
}

prompt_device_name() {
  prompt_device_name_default="${DEVICE_LOGIN_DEFAULT_NAME}"
  if [ -f "${REPO_ROOT}/mise.local.toml" ] \
    && prompt_device_name_saved=$(mise set --file "${REPO_ROOT}/mise.local.toml" AWS_PROFILE 2> /dev/null); then
    case "${prompt_device_name_saved}" in
      '' | ca | default | pandoks-dev | pandoks-production | pandoks-pulumi-state) ;;
      *) prompt_device_name_default="${prompt_device_name_saved}" ;;
    esac
  fi
  if [ -t 0 ]; then
    printf "%b│%b  Device / AWS profile name [%s]: " "${DIM}" "${NORMAL}" "${prompt_device_name_default}" >&2
  fi
  prompt_device_name_input=''
  if IFS= read -r prompt_device_name_input || [ -n "${prompt_device_name_input}" ]; then
    prompt_device_name_value=${prompt_device_name_input:-${prompt_device_name_default}}
  else
    [ -t 0 ] && printf '\n' >&2
    prompt_device_name_value=${prompt_device_name_default}
  fi
  validate_device_name "${prompt_device_name_value}"
  printf '%s\n' "${prompt_device_name_value}"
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

ensure_device_login_ca() {
  ensure_device_login_ca_key="${DEVICE_LOGIN_DIR}/ca.key"
  ensure_device_login_ca_certificate="${DEVICE_LOGIN_DIR}/ca.pem"
  ensure_device_login_ca_created=0

  if [ -f "${ensure_device_login_ca_certificate}" ]; then
    print_ok "Device login CA (${ensure_device_login_ca_certificate})"
  else
    [ ! -f "${ensure_device_login_ca_key}" ] \
      || die "CA key already exists without ${ensure_device_login_ca_certificate}: ${ensure_device_login_ca_key}"
    (: < /dev/tty) 2> /dev/null || die "'pnpm bootstrap' needs a terminal for the CA key passphrase"

    ensure_device_login_dir
    DEVICE_LOGIN_TEMP_DIR=$(umask 077 && mktemp -d "${DEVICE_LOGIN_DIR}/.tmp.XXXXXX")

    # NOTE: explicit -config avoids OpenSSL 4 failing when its default openssl.cnf is absent
    (
      umask 077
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
    )
    mv "${DEVICE_LOGIN_TEMP_DIR}/ca.key" "${ensure_device_login_ca_key}"
    mv "${DEVICE_LOGIN_TEMP_DIR}/ca.pem" "${ensure_device_login_ca_certificate}"
    remove_device_login_temp_dir

    ensure_device_login_ca_created=1
    print_added "Device login CA (${ensure_device_login_ca_certificate})"
  fi

  if [ "${ensure_device_login_ca_created}" -eq 1 ] || ! grep -q 'DeviceLoginCaCertificate:' "${REPO_ROOT}/Pulumi.dev.yaml" 2> /dev/null; then
    printf "%b│%b  CA key: %s (passphrase-protected; move offline after issuing device certificates)\n" "${DIM}" "${NORMAL}" "${ensure_device_login_ca_key}"
    printf "%b│%b\n" "${DIM}" "${NORMAL}"
    printf "%b│%b  %bStore the CA certificate in Pulumi%b\n" "${DIM}" "${NORMAL}" "${BOLD}" "${NORMAL}"
    printf "%b│%b  %bpulumi config set --raw --stack dev DeviceLoginCaCertificate < %s%b\n" "${DIM}" "${NORMAL}" "${CYAN}" "${ensure_device_login_ca_certificate}" "${NORMAL}"
  fi
}

ensure_device_certificate() {
  ensure_device_certificate_name=$1

  ensure_device_certificate_ca_key="${DEVICE_LOGIN_DIR}/ca.key"
  ensure_device_certificate_ca_certificate="${DEVICE_LOGIN_DIR}/ca.pem"
  ensure_device_certificate_certificate="${DEVICE_LOGIN_DIR}/${ensure_device_certificate_name}.pem"
  ensure_device_certificate_key="${DEVICE_LOGIN_DIR}/${ensure_device_certificate_name}.key"
  ensure_device_certificate_os=$(uname -s)
  ensure_device_certificate_expired=''

  [ -f "${ensure_device_certificate_ca_certificate}" ] \
    || die "Missing CA certificate: ${ensure_device_certificate_ca_certificate} (copy it from the CA machine, where 'pnpm bootstrap' creates it)"

  if [ "${ensure_device_certificate_os}" = "Darwin" ]; then
    ensure_device_certificate_keychain=$(security login-keychain 2> /dev/null | sed 's/^[[:space:]]*"//;s/"[[:space:]]*$//')
    [ -n "${ensure_device_certificate_keychain}" ] || die "Could not locate macOS login keychain"

    ensure_device_certificate_identities=$(find_device_identities "${ensure_device_certificate_name}" "${ensure_device_certificate_keychain}" "${ensure_device_certificate_ca_certificate}")
    ensure_device_certificate_foreign=$(printf '%s\n' "${ensure_device_certificate_identities}" | sed -n 's/^foreign //p' | tr '\n' ' ')
    [ -z "${ensure_device_certificate_foreign}" ] \
      || die "Login keychain has CN=${ensure_device_certificate_name} identities from another CA, which aws_signing_helper cannot tell apart; delete each with 'security delete-identity -Z <hash>' or use another device name: ${ensure_device_certificate_foreign}"
    if printf '%s\n' "${ensure_device_certificate_identities}" | grep -q '^valid '; then
      print_ok "Device certificate ${ensure_device_certificate_name} (login keychain)"
      return 0
    fi
    ensure_device_certificate_expired=$(printf '%s\n' "${ensure_device_certificate_identities}" | sed -n 's/^expired //p')
  else
    if [ -f "${ensure_device_certificate_certificate}" ] \
      && [ -f "${ensure_device_certificate_key}" ] \
      && verify_certificate_ca "${ensure_device_certificate_ca_certificate}" < "${ensure_device_certificate_certificate}" \
      && openssl x509 -checkend 0 -noout -in "${ensure_device_certificate_certificate}" > /dev/null 2>&1; then
      print_ok "Device certificate ${ensure_device_certificate_name} (${ensure_device_certificate_certificate})"
      return 0
    fi
  fi

  [ -f "${ensure_device_certificate_ca_key}" ] \
    || die "Missing CA private key: ${ensure_device_certificate_ca_key} (copy your offline CA key back to issue or renew)"
  (: < /dev/tty) 2> /dev/null || die "Issuing a device certificate needs a terminal for the CA key passphrase"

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
    -subj "/CN=${ensure_device_certificate_name}" \
    -config "${DEVICE_LOGIN_TEMP_DIR}/device.cnf" \
    -out "${DEVICE_LOGIN_TEMP_DIR}/device.csr"
  run_openssl x509 -req \
    -in "${DEVICE_LOGIN_TEMP_DIR}/device.csr" \
    -CA "${ensure_device_certificate_ca_certificate}" \
    -CAkey "${ensure_device_certificate_ca_key}" \
    -CAcreateserial \
    -CAserial "${DEVICE_LOGIN_DIR}/ca.srl" \
    -days 365 \
    -sha256 \
    -extfile "${DEVICE_LOGIN_TEMP_DIR}/device.cnf" \
    -extensions v3_device \
    -out "${DEVICE_LOGIN_TEMP_DIR}/device.pem"

  if [ "${ensure_device_certificate_os}" = "Darwin" ]; then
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

    if [ -n "${ensure_device_certificate_expired}" ]; then
      while IFS= read -r ensure_device_certificate_hash; do
        security delete-identity -Z "${ensure_device_certificate_hash}" "${ensure_device_certificate_keychain}" > /dev/null
      done << EOF
${ensure_device_certificate_expired}
EOF
    fi

    security import "${DEVICE_LOGIN_TEMP_DIR}/device.p12" -k "${ensure_device_certificate_keychain}" -f pkcs12 -x -P device-login > /dev/null

    print_added "Device certificate ${ensure_device_certificate_name} (login keychain)"
  else
    mv "${DEVICE_LOGIN_TEMP_DIR}/device.key" "${ensure_device_certificate_key}"
    mv "${DEVICE_LOGIN_TEMP_DIR}/device.pem" "${ensure_device_certificate_certificate}"
    print_added "Device certificate ${ensure_device_certificate_name} (${ensure_device_certificate_certificate})"
  fi

  remove_device_login_temp_dir
}

ensure_device_login_profile() {
  ensure_device_login_profile_name=$1
  ensure_device_login_profile_trust_anchor_arn=$2
  ensure_device_login_profile_profile_arn=$3
  ensure_device_login_profile_role_arn=$4

  command -v aws_signing_helper > /dev/null 2>&1 \
    || die "aws_signing_helper is not on PATH: https://docs.aws.amazon.com/rolesanywhere/latest/userguide/credential-helper.html"

  if [ -z "${ensure_device_login_profile_trust_anchor_arn}" ]; then
    if aws configure list-profiles 2> /dev/null | grep -Fqx "${ensure_device_login_profile_name}"; then
      ensure_device_login_profile_outputs=$(AWS_PROFILE="${ensure_device_login_profile_name}" pulumi stack output --stack dev --json) \
        || die "Could not read Pulumi dev stack outputs; deploy the dev stack first or pass --trust-anchor-arn, --profile-arn, and --role-arn"
    else
      ensure_device_login_profile_outputs=$(pulumi stack output --stack dev --json) \
        || die "Could not read Pulumi dev stack outputs; deploy the dev stack first or pass --trust-anchor-arn, --profile-arn, and --role-arn"
    fi
    ensure_device_login_profile_trust_anchor_arn=$(printf '%s\n' "${ensure_device_login_profile_outputs}" | jq -r '.DeviceLoginTrustAnchorArn // empty')
    ensure_device_login_profile_profile_arn=$(printf '%s\n' "${ensure_device_login_profile_outputs}" | jq -r '.DeviceLoginProfileArn // empty')
    ensure_device_login_profile_role_arn=$(printf '%s\n' "${ensure_device_login_profile_outputs}" | jq -r '.DeviceLoginRoleArn // empty')
    if [ -z "${ensure_device_login_profile_trust_anchor_arn}" ] \
      || [ -z "${ensure_device_login_profile_profile_arn}" ] \
      || [ -z "${ensure_device_login_profile_role_arn}" ]; then
      die "Missing DeviceLogin* outputs on Pulumi dev stack; deploy the dev stack first or pass --trust-anchor-arn, --profile-arn, and --role-arn"
    fi
  fi

  if [ "$(uname -s)" = "Darwin" ]; then
    ensure_device_login_profile_certificate_source="--cert-selector \"Key=x509Subject,Value=CN=${ensure_device_login_profile_name}\""
  else
    ensure_device_login_profile_certificate_source="--certificate \"${DEVICE_LOGIN_DIR}/${ensure_device_login_profile_name}.pem\" --private-key \"${DEVICE_LOGIN_DIR}/${ensure_device_login_profile_name}.key\""
  fi
  ensure_device_login_profile_credential_process="aws_signing_helper credential-process ${ensure_device_login_profile_certificate_source} --trust-anchor-arn ${ensure_device_login_profile_trust_anchor_arn} --profile-arn ${ensure_device_login_profile_profile_arn} --role-arn ${ensure_device_login_profile_role_arn}"

  ensure_device_login_profile_file="${AWS_CONFIG_FILE:-${HOME}/.aws/config}"
  if [ "$(aws configure get region --profile "${ensure_device_login_profile_name}" 2> /dev/null)" = "${PULUMI_AWS_REGION}" ] \
    && [ "$(aws configure get credential_process --profile "${ensure_device_login_profile_name}" 2> /dev/null)" = "${ensure_device_login_profile_credential_process}" ]; then
    print_ok "AWS profile ${ensure_device_login_profile_name} (${ensure_device_login_profile_file})"
    return 0
  fi

  ensure_device_login_profile_backup=''
  if [ -f "${ensure_device_login_profile_file}" ]; then
    ensure_device_login_profile_backup="${ensure_device_login_profile_file}.backup.$(date +%Y%m%d%H%M%S)"
    cp -p "${ensure_device_login_profile_file}" "${ensure_device_login_profile_backup}"
  fi

  aws configure set region "${PULUMI_AWS_REGION}" --profile "${ensure_device_login_profile_name}"
  aws configure set credential_process "${ensure_device_login_profile_credential_process}" --profile "${ensure_device_login_profile_name}"

  print_added "AWS profile ${ensure_device_login_profile_name} (${ensure_device_login_profile_file})"
  if [ -n "${ensure_device_login_profile_backup}" ]; then
    printf "%b│%b  Backup: %s\n" "${DIM}" "${NORMAL}" "${ensure_device_login_profile_backup}"
  fi
}

ensure_mise_aws_profile() {
  ensure_mise_aws_profile_name=$1
  ensure_mise_aws_profile_file="${REPO_ROOT}/mise.local.toml"

  if [ -f "${ensure_mise_aws_profile_file}" ] \
    && ensure_mise_aws_profile_current=$(mise set --file "${ensure_mise_aws_profile_file}" AWS_PROFILE 2> /dev/null) \
    && [ "${ensure_mise_aws_profile_current}" = "${ensure_mise_aws_profile_name}" ]; then
    print_ok "mise AWS_PROFILE=${ensure_mise_aws_profile_name} (mise.local.toml)"
  else
    mise set --file "${ensure_mise_aws_profile_file}" "AWS_PROFILE=${ensure_mise_aws_profile_name}" > /dev/null
    mise trust --quiet "${ensure_mise_aws_profile_file}"
    print_added "mise AWS_PROFILE=${ensure_mise_aws_profile_name} (mise.local.toml)"
  fi
}

verify_device_login() {
  verify_device_login_profile=$1
  verify_device_login_account_id=$(read_pulumi_allowed_account_id dev)
  [ -n "${verify_device_login_account_id}" ] || die "Could not read aws:allowedAccountIds from Pulumi.dev.yaml"
  verify_device_login_arn=$(aws sts get-caller-identity --profile "${verify_device_login_profile}" --query Arn --output text) \
    || die "AWS device login verification failed for profile '${verify_device_login_profile}'"

  case "${verify_device_login_arn}" in
    "arn:aws:sts::${verify_device_login_account_id}:assumed-role/device-login/"*)
      print_ok "AWS device login (${verify_device_login_arn})"
      ;;
    *)
      die "Profile '${verify_device_login_profile}' resolved to ${verify_device_login_arn}, not the dev device-login role (account ${verify_device_login_account_id})"
      ;;
  esac
}
