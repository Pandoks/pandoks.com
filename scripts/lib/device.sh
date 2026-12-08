# shellcheck shell=sh

readonly DEVICE_LOGIN_CA_CN='pandoks-device-login-ca'
readonly DEVICE_LOGIN_DIR="${HOME}/.pandoks/device-login"
readonly DEVICE_LOGIN_DEFAULT_NAME='pandoks-host'

DEVICE_LOGIN_TEMP_DIR=''

run_openssl() {
  if ! run_openssl_output=$(openssl "$@" 2>&1); then
    [ -n "${run_openssl_output}" ] && printf '%s\n' "${run_openssl_output}" >&2
    die "openssl $1 failed"
  fi
}

ensure_openssl_mldsa() {
  command -v openssl > /dev/null 2>&1 || die "OpenSSL 3.5+ with ML-DSA-65 support is required"
  openssl list -signature-algorithms 2> /dev/null | grep -q 'ML-DSA-65' \
    || die "OpenSSL 3.5+ with ML-DSA-65 support is required (found $(openssl version 2>&1); on macOS install Homebrew openssl and put it ahead of /usr/bin on PATH)"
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
  if ! IFS= read -r prompt_device_name_input && [ -z "${prompt_device_name_input}" ] && [ -t 0 ]; then
    printf '\n' >&2
  fi
  prompt_device_name_value=${prompt_device_name_input:-${prompt_device_name_default}}
  validate_device_name "${prompt_device_name_value}"
  printf '%s\n' "${prompt_device_name_value}"
}

has_pulumi_dev_stack() {
  has_pulumi_dev_stack_list=$(pulumi stack ls --json) \
    || die "Could not list Pulumi stacks"
  printf '%s\n' "${has_pulumi_dev_stack_list}" | jq -e 'any(.[]; .name == "dev")' > /dev/null
}

ensure_device_login_ca() {
  ensure_device_login_ca_key="${DEVICE_LOGIN_DIR}/ca.key"
  ensure_device_login_ca_certificate="${DEVICE_LOGIN_DIR}/ca.pem"

  if [ -f "${ensure_device_login_ca_certificate}" ]; then
    print_ok "Device login CA (${ensure_device_login_ca_certificate})"
    return 0
  fi

  [ ! -f "${ensure_device_login_ca_key}" ] \
    || die "CA key already exists without ${ensure_device_login_ca_certificate}: ${ensure_device_login_ca_key}"
  if has_pulumi_dev_stack && pulumi config get --stack dev DeviceLoginCaCertificate > /dev/null 2>&1; then
    die "DeviceLoginCaCertificate is already set in Pulumi.dev.yaml, but ${ensure_device_login_ca_certificate} is missing; copy your existing ca.pem there, or run 'pulumi config rm --stack dev DeviceLoginCaCertificate' first to rotate the CA"
  fi
  ensure_openssl_mldsa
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
    run_openssl genpkey -algorithm ML-DSA-65 -out "${DEVICE_LOGIN_TEMP_DIR}/ca.raw.key"
    run_openssl pkcs8 -topk8 -v2 aes-256-cbc -scrypt -in "${DEVICE_LOGIN_TEMP_DIR}/ca.raw.key" -out "${DEVICE_LOGIN_TEMP_DIR}/ca.key"
    rm -f "${DEVICE_LOGIN_TEMP_DIR}/ca.raw.key"
    if openssl pkey -in "${DEVICE_LOGIN_TEMP_DIR}/ca.key" -passin pass: -noout > /dev/null 2>&1; then
      die "CA key passphrase cannot be empty"
    fi
    run_openssl req -new -x509 \
      -key "${DEVICE_LOGIN_TEMP_DIR}/ca.key" \
      -days 3650 \
      -subj "/CN=${DEVICE_LOGIN_CA_CN}" \
      -config "${DEVICE_LOGIN_TEMP_DIR}/ca.cnf" \
      -extensions v3_ca \
      -out "${DEVICE_LOGIN_TEMP_DIR}/ca.pem"
  )
  mv "${DEVICE_LOGIN_TEMP_DIR}/ca.key" "${ensure_device_login_ca_key}"
  mv "${DEVICE_LOGIN_TEMP_DIR}/ca.pem" "${ensure_device_login_ca_certificate}"
  remove_device_login_temp_dir

  print_added "Device login CA (${ensure_device_login_ca_certificate})"
  printf "%b│%b  CA key: %s (AES-256 encrypted; move offline after issuing device certificates)\n" "${DIM}" "${NORMAL}" "${ensure_device_login_ca_key}"
}

ensure_device_login_pulumi_config() {
  ensure_device_login_pulumi_config_kms_alias=$1
  ensure_device_login_pulumi_config_ca_certificate="${DEVICE_LOGIN_DIR}/ca.pem"

  if ! has_pulumi_dev_stack; then
    printf "%b│%b  %bPulumi dev stack not initialized yet; run:%b\n" "${DIM}" "${NORMAL}" "${YELLOW}" "${NORMAL}"
    printf "%b│%b  %bpulumi stack init dev --no-select --secrets-provider \"awskms://alias/%s?region=%s\"%b\n" "${DIM}" "${NORMAL}" "${CYAN}" "${ensure_device_login_pulumi_config_kms_alias}" "${PULUMI_AWS_REGION}" "${NORMAL}"
    printf "%b│%b  %bpnpm bootstrap%b\n" "${DIM}" "${NORMAL}" "${CYAN}" "${NORMAL}"
    return 0
  fi

  ensure_device_login_pulumi_config_ca_expected=$(cat "${ensure_device_login_pulumi_config_ca_certificate}")
  ensure_device_login_pulumi_config_ca_current=$(pulumi config get --stack dev DeviceLoginCaCertificate 2> /dev/null) || ensure_device_login_pulumi_config_ca_current=''

  if [ "${ensure_device_login_pulumi_config_ca_current}" = "${ensure_device_login_pulumi_config_ca_expected}" ]; then
    print_ok "Pulumi dev DeviceLoginCaCertificate"
  elif [ -n "${ensure_device_login_pulumi_config_ca_current}" ]; then
    die "DeviceLoginCaCertificate in Pulumi.dev.yaml does not match ${ensure_device_login_pulumi_config_ca_certificate}; run 'pulumi config rm --stack dev DeviceLoginCaCertificate' first to replace it"
  else
    pulumi config set --raw --stack dev DeviceLoginCaCertificate < "${ensure_device_login_pulumi_config_ca_certificate}"
    print_added "Pulumi dev DeviceLoginCaCertificate"
    printf "%b│%b\n" "${DIM}" "${NORMAL}"
    printf "%b│%b  %bNext: commit/PR Pulumi.dev.yaml and deploy dev%b\n" "${DIM}" "${NORMAL}" "${BOLD}" "${NORMAL}"
    printf "%b│%b  %bpulumi up --stack dev%b\n" "${DIM}" "${NORMAL}" "${CYAN}" "${NORMAL}"
  fi
}

read_device_login_outputs() {
  read_device_login_outputs_json=$(pulumi stack output --stack dev --json) \
    || die "Could not read Pulumi dev stack outputs; run 'pnpm bootstrap' and 'pulumi up --stack dev' first"
  if ! printf '%s\n' "${read_device_login_outputs_json}" \
    | jq -e '(.DeviceLoginTrustAnchorArn // "") != "" and (.DeviceLoginProfileArn // "") != "" and (.DeviceLoginRoleArn // "") != ""' > /dev/null; then
    die "Missing DeviceLogin* outputs on Pulumi dev stack; run 'pnpm bootstrap' and 'pulumi up --stack dev' first"
  fi
  printf '%s\n' "${read_device_login_outputs_json}"
}

read_device_login_allowlist() {
  read_device_login_allowlist_name=$1
  read_device_login_allowlist_outputs=$2

  read_device_login_allowlist_config_json=$(pulumi config --stack dev --json) \
    || die "Could not read Pulumi dev config"
  read_device_login_allowlist_current_json=$(printf '%s\n' "${read_device_login_allowlist_config_json}" \
    | jq -ce --arg key "${PULUMI_PROJECT}:DeviceLoginDeviceNames" 'if has($key) then .[$key].value | fromjson? | select(type == "array") else [] end') \
    || die "Invalid DeviceLoginDeviceNames in Pulumi.dev.yaml (expected a JSON array)"
  read_device_login_allowlist_revoked_json=$(printf '%s\n' "${read_device_login_allowlist_config_json}" \
    | jq -ce --arg key "${PULUMI_PROJECT}:DeviceLoginRevokedDeviceNames" 'if has($key) then .[$key].value | fromjson? | select(type == "array") else [] end') \
    || die "Invalid DeviceLoginRevokedDeviceNames in Pulumi.dev.yaml (expected a JSON array)"

  printf '%s\n' "${read_device_login_allowlist_outputs}" \
    | jq -e --argjson revoked "${read_device_login_allowlist_revoked_json}" \
      '((.DeviceLoginRevokedDeviceNames // []) | sort) == ($revoked | sort)' > /dev/null \
    || die "DeviceLoginRevokedDeviceNames in Pulumi.dev.yaml differs from deployed dev; sync with main first"

  if printf '%s\n' "${read_device_login_allowlist_revoked_json}" \
    | jq -e --arg name "${read_device_login_allowlist_name}" 'any(.[]; . == $name)' > /dev/null; then
    die "Device name '${read_device_login_allowlist_name}' is revoked in DeviceLoginRevokedDeviceNames; choose a new device name"
  fi

  printf '%s\n' "${read_device_login_allowlist_outputs}" \
    | jq -e --argjson config "${read_device_login_allowlist_current_json}" --arg name "${read_device_login_allowlist_name}" \
      '((.DeviceLoginDeviceNames // []) - [$name] | sort) == ($config - [$name] | sort)' > /dev/null \
    || die "DeviceLoginDeviceNames in Pulumi.dev.yaml differs from deployed dev; sync with main first"

  printf '%s\n' "${read_device_login_allowlist_current_json}"
}

ensure_device_allowlisted() {
  ensure_device_allowlisted_name=$1
  ensure_device_allowlisted_outputs=$2
  ensure_device_allowlisted_current_json=$3
  ensure_device_allowlisted_config_updated=0

  if ! printf '%s\n' "${ensure_device_allowlisted_current_json}" \
    | jq -e --arg name "${ensure_device_allowlisted_name}" 'any(.[]; . == $name)' > /dev/null; then
    ensure_device_allowlisted_payload=$(printf '%s\n' "${ensure_device_allowlisted_current_json}" \
      | jq -c --arg name "${ensure_device_allowlisted_name}" '. + [$name] | {DeviceLoginDeviceNames: {value: tojson, objectValue: ., secret: false}}')
    pulumi config set-all --stack dev --json "${ensure_device_allowlisted_payload}"
    ensure_device_allowlisted_config_updated=1
  fi

  if [ "${ensure_device_allowlisted_config_updated}" -eq 0 ] \
    && printf '%s\n' "${ensure_device_allowlisted_outputs}" \
    | jq -e --arg name "${ensure_device_allowlisted_name}" '(.DeviceLoginDeviceNames // []) | any(.[]; . == $name)' > /dev/null; then
    print_ok "Pulumi dev DeviceLoginDeviceNames (${ensure_device_allowlisted_name})"
    return 0
  fi

  pulumi up --stack dev --yes \
    --target "urn:pulumi:dev::${PULUMI_PROJECT}::aws:iam/role:Role::DeviceLoginRole" \
    --target "urn:pulumi:dev::${PULUMI_PROJECT}::aws:rolesanywhere/profile:Profile::DeviceLoginProfile" \
    || die "Could not update dev device-login allowlist in AWS"

  if [ "${ensure_device_allowlisted_config_updated}" -eq 1 ]; then
    print_added "Pulumi dev DeviceLoginDeviceNames (${ensure_device_allowlisted_name})"
    printf "%b│%b  Commit/PR Pulumi.dev.yaml to keep '%s' in DeviceLoginDeviceNames\n" "${DIM}" "${NORMAL}" "${ensure_device_allowlisted_name}"
  else
    print_added "Deployed dev DeviceLoginDeviceNames (${ensure_device_allowlisted_name})"
  fi
}

ensure_device_certificate() {
  ensure_device_certificate_name=$1

  ensure_device_certificate_ca_key="${DEVICE_LOGIN_DIR}/ca.key"
  ensure_device_certificate_ca_certificate="${DEVICE_LOGIN_DIR}/ca.pem"
  ensure_device_certificate_certificate="${DEVICE_LOGIN_DIR}/${ensure_device_certificate_name}.pem"
  ensure_device_certificate_key="${DEVICE_LOGIN_DIR}/${ensure_device_certificate_name}.key"

  [ -f "${ensure_device_certificate_ca_certificate}" ] \
    || die "Missing CA certificate: ${ensure_device_certificate_ca_certificate} (copy it from the admin machine, where 'pnpm bootstrap' creates it)"
  ensure_openssl_mldsa

  if [ -f "${ensure_device_certificate_certificate}" ] \
    && [ -f "${ensure_device_certificate_key}" ] \
    && openssl verify -trusted "${ensure_device_certificate_ca_certificate}" "${ensure_device_certificate_certificate}" > /dev/null 2>&1 \
    && [ "$(openssl x509 -noout -subject -nameopt RFC2253 -in "${ensure_device_certificate_certificate}" 2> /dev/null | sed -n 's/^subject=[[:space:]]*//p')" = "CN=${ensure_device_certificate_name}" ]; then
    print_ok "Device certificate ${ensure_device_certificate_name} (${ensure_device_certificate_certificate})"
    return 0
  fi

  [ -f "${ensure_device_certificate_ca_key}" ] \
    || die "Missing CA private key: ${ensure_device_certificate_ca_key} (copy your offline CA key back to issue or renew)"
  (: < /dev/tty) 2> /dev/null || die "Issuing a device certificate needs a terminal for the CA key passphrase"

  ensure_device_login_dir
  DEVICE_LOGIN_TEMP_DIR=$(umask 077 && mktemp -d "${DEVICE_LOGIN_DIR}/.tmp.XXXXXX")

  (
    umask 077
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
    run_openssl genpkey -algorithm ML-DSA-65 -out "${DEVICE_LOGIN_TEMP_DIR}/device.key"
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
      -extfile "${DEVICE_LOGIN_TEMP_DIR}/device.cnf" \
      -extensions v3_device \
      -out "${DEVICE_LOGIN_TEMP_DIR}/device.pem"
  )
  mv "${DEVICE_LOGIN_TEMP_DIR}/device.key" "${ensure_device_certificate_key}"
  mv "${DEVICE_LOGIN_TEMP_DIR}/device.pem" "${ensure_device_certificate_certificate}"
  remove_device_login_temp_dir

  print_added "Device certificate ${ensure_device_certificate_name} (${ensure_device_certificate_certificate})"
}

ensure_device_login_profile() {
  ensure_device_login_profile_name=$1
  ensure_device_login_profile_outputs=$2

  ensure_device_login_profile_trust_anchor_arn=$(printf '%s\n' "${ensure_device_login_profile_outputs}" | jq -r '.DeviceLoginTrustAnchorArn')
  ensure_device_login_profile_profile_arn=$(printf '%s\n' "${ensure_device_login_profile_outputs}" | jq -r '.DeviceLoginProfileArn')
  ensure_device_login_profile_role_arn=$(printf '%s\n' "${ensure_device_login_profile_outputs}" | jq -r '.DeviceLoginRoleArn')

  ensure_device_login_profile_credential_process="aws_signing_helper credential-process --certificate \"${DEVICE_LOGIN_DIR}/${ensure_device_login_profile_name}.pem\" --private-key \"${DEVICE_LOGIN_DIR}/${ensure_device_login_profile_name}.key\" --trust-anchor-arn ${ensure_device_login_profile_trust_anchor_arn} --profile-arn ${ensure_device_login_profile_profile_arn} --role-arn ${ensure_device_login_profile_role_arn}"

  ensure_device_login_profile_content=$(printf '[%s]\nregion = %s\ncredential_process = %s' "${ensure_device_login_profile_name}" "${PULUMI_AWS_REGION}" "${ensure_device_login_profile_credential_process}")
  if [ -f "${AWS_SHARED_CREDENTIALS_FILE}" ] && [ "$(cat "${AWS_SHARED_CREDENTIALS_FILE}")" = "${ensure_device_login_profile_content}" ]; then
    print_ok "AWS profile ${ensure_device_login_profile_name} (${AWS_SHARED_CREDENTIALS_FILE})"
  else
    printf '%s\n' "${ensure_device_login_profile_content}" > "${AWS_SHARED_CREDENTIALS_FILE}"
    print_added "AWS profile ${ensure_device_login_profile_name} (${AWS_SHARED_CREDENTIALS_FILE})"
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
  verify_device_login_outputs=$2
  verify_device_login_account_id=$(read_pulumi_allowed_account_id dev)
  [ -n "${verify_device_login_account_id}" ] || die "Could not read aws:allowedAccountIds from Pulumi.dev.yaml"

  verify_device_login_max_attempts=1
  if ! printf '%s\n' "${verify_device_login_outputs}" \
    | jq -e --arg name "${verify_device_login_profile}" '(.DeviceLoginDeviceNames // []) | any(.[]; . == $name)' > /dev/null; then
    verify_device_login_max_attempts=6
  fi

  verify_device_login_attempt=1
  verify_device_login_arn=''
  while [ "${verify_device_login_attempt}" -le "${verify_device_login_max_attempts}" ]; do
    if verify_device_login_arn=$(aws sts get-caller-identity --profile "${verify_device_login_profile}" --query Arn --output text); then
      break
    fi
    if [ "${verify_device_login_attempt}" -eq "${verify_device_login_max_attempts}" ]; then
      die "AWS device login verification failed for profile '${verify_device_login_profile}'"
    fi
    sleep 2
    verify_device_login_attempt=$((verify_device_login_attempt + 1))
  done

  case "${verify_device_login_arn}" in
    "arn:aws:sts::${verify_device_login_account_id}:assumed-role/device-login/"*)
      print_ok "AWS device login (${verify_device_login_arn})"
      ;;
    *)
      die "Profile '${verify_device_login_profile}' resolved to ${verify_device_login_arn}, not the dev device-login role (account ${verify_device_login_account_id})"
      ;;
  esac
}
