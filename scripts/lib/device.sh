# shellcheck shell=sh

readonly DEVICE_LOGIN_CA_CN='pandoks-device-login-ca'
readonly DEVICE_LOGIN_DIR="${HOME}/.pandoks/device-login"
readonly DEVICE_LOGIN_PROFILE_FILE="${DEVICE_LOGIN_DIR}/profile"
readonly DEVICE_LOGIN_DEFAULT_NAME='pandoks-host'
readonly DEVICE_LOGIN_MAX_DAYS=3650
readonly DEVICE_LOGIN_RENEW_WINDOW_SECONDS=2592000
readonly SSM_DEVICE_LOGIN_CA_KEY_NAME='/device-login/ca-key'

DEVICE_LOGIN_TEMP_DIR=''
DEVICE_LOGIN_SSO_USED=false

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

logout_device_login_sso() {
  if [ "${DEVICE_LOGIN_SSO_USED}" = true ]; then
    DEVICE_LOGIN_SSO_USED=false
    if [ "${1:-}" = 'best-effort' ]; then
      if ! env -u AWS_PROFILE aws sso logout > /dev/null 2>&1; then
        log_warn "Could not sign out of AWS SSO; run 'aws sso logout'"
      fi
    else
      env -u AWS_PROFILE aws sso logout
      print_ok "AWS SSO logout"
    fi
  fi
}

read_saved_device_profile() {
  [ -f "${DEVICE_LOGIN_PROFILE_FILE}" ] || return 1
  sed -n '1s/^[[:space:]]*//;1s/[[:space:]]*$//p' "${DEVICE_LOGIN_PROFILE_FILE}"
}

validate_device_name() {
  validate_device_name_value=$1
  if ! (
    LC_ALL=C
    case "${validate_device_name_value}" in
      '' | default | pandoks-dev | pandoks-production | pandoks-pulumi-state | -* | .* | *[!A-Za-z0-9._-]*)
        exit 1
        ;;
    esac
  ) then
    die "Invalid device name '${validate_device_name_value}': use ASCII letters, digits, '.', '_', or '-' (cannot be 'default', 'pandoks-dev', 'pandoks-production', 'pandoks-pulumi-state', or start with '-' or '.')"
  fi
  [ "${#validate_device_name_value}" -le 64 ] \
    || die "Invalid device name '${validate_device_name_value}': must be at most 64 characters (X.509 CN limit)"
}

validate_device_days() {
  validate_device_days_value=$1
  if ! (
    LC_ALL=C
    case "${validate_device_days_value}" in
      '' | 0* | *[!0-9]*) exit 1 ;;
    esac
  ) || [ "${#validate_device_days_value}" -gt "${#DEVICE_LOGIN_MAX_DAYS}" ] \
    || [ "${validate_device_days_value}" -gt "${DEVICE_LOGIN_MAX_DAYS}" ]; then
    die "Invalid --days '${validate_device_days_value}': expected an integer from 1 to ${DEVICE_LOGIN_MAX_DAYS} (certs expire with the 10-year CA)"
  fi
}

prompt_device_name() {
  prompt_device_name_default="${DEVICE_LOGIN_DEFAULT_NAME}"
  if prompt_device_name_saved=$(read_saved_device_profile); then
    case "${prompt_device_name_saved}" in
      '' | default | pandoks-dev | pandoks-production | pandoks-pulumi-state) ;;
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

ensure_device_login_ca() {
  ensure_device_login_ca_prod_kms_alias=$1

  # NOTE: describe instead of get-parameter --with-decryption, so checking never reads the CA key
  ensure_device_login_ca_ssm_count=$(aws ssm describe-parameters \
    --profile pandoks-production \
    --region "${PULUMI_AWS_REGION}" \
    --parameter-filters "Key=Name,Option=Equals,Values=${SSM_DEVICE_LOGIN_CA_KEY_NAME}" \
    --query 'length(Parameters)' \
    --output json)

  ensure_device_login_ca_config_json=$(pulumi config --stack dev --json) \
    || die "Could not read Pulumi dev config"
  ensure_device_login_ca_has_certificate=false
  if printf '%s\n' "${ensure_device_login_ca_config_json}" \
    | jq -e --arg key "${PULUMI_PROJECT}:DeviceLoginCaCertificate" 'has($key) and ((.[$key].value // "") != "")' > /dev/null; then
    ensure_device_login_ca_has_certificate=true
  fi

  if [ "${ensure_device_login_ca_ssm_count}" -gt 0 ] && [ "${ensure_device_login_ca_has_certificate}" = true ]; then
    print_ok "SSM ${SSM_DEVICE_LOGIN_CA_KEY_NAME} (pandoks-production)"
    print_ok "Pulumi dev DeviceLoginCaCertificate"
    return 0
  elif [ "${ensure_device_login_ca_ssm_count}" -gt 0 ]; then
    die "SSM ${SSM_DEVICE_LOGIN_CA_KEY_NAME} exists in pandoks-production, but DeviceLoginCaCertificate is missing in Pulumi.dev.yaml; sync with main or run 'aws ssm delete-parameter --profile pandoks-production --region ${PULUMI_AWS_REGION} --name ${SSM_DEVICE_LOGIN_CA_KEY_NAME}' first to rotate the CA"
  elif [ "${ensure_device_login_ca_has_certificate}" = true ]; then
    die "DeviceLoginCaCertificate is already set in Pulumi.dev.yaml, but SSM ${SSM_DEVICE_LOGIN_CA_KEY_NAME} is missing in pandoks-production; run 'pulumi config rm --stack dev DeviceLoginCaCertificate' first to rotate the CA"
  fi

  ensure_openssl_mldsa
  DEVICE_LOGIN_TEMP_DIR=$(umask 077 && mktemp -d)

  # NOTE: explicit -config avoids OpenSSL 4 failing when its default openssl.cnf is absent
  #       seed-only ML-DSA-65 is 128 bytes so the CA key fits in standard 4 KB SSM parameters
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
    run_openssl genpkey \
      -algorithm ML-DSA-65 \
      -provparam ml-dsa.output_formats=seed-only \
      -out "${DEVICE_LOGIN_TEMP_DIR}/ca.key"
    run_openssl req -new -x509 \
      -key "${DEVICE_LOGIN_TEMP_DIR}/ca.key" \
      -days 3650 \
      -subj "/CN=${DEVICE_LOGIN_CA_CN}" \
      -config "${DEVICE_LOGIN_TEMP_DIR}/ca.cnf" \
      -extensions v3_ca \
      -out "${DEVICE_LOGIN_TEMP_DIR}/ca.pem"
  )
  pulumi config set --raw --stack dev DeviceLoginCaCertificate < "${DEVICE_LOGIN_TEMP_DIR}/ca.pem"
  aws ssm put-parameter \
    --profile pandoks-production \
    --region "${PULUMI_AWS_REGION}" \
    --type SecureString \
    --key-id "alias/${ensure_device_login_ca_prod_kms_alias}" \
    --name "${SSM_DEVICE_LOGIN_CA_KEY_NAME}" \
    --value "file://${DEVICE_LOGIN_TEMP_DIR}/ca.key" > /dev/null
  remove_device_login_temp_dir

  print_added "SSM ${SSM_DEVICE_LOGIN_CA_KEY_NAME} (pandoks-production)"
  print_added "Pulumi dev DeviceLoginCaCertificate"
  printf "%b│%b\n" "${DIM}" "${NORMAL}"
  printf "%b│%b  %bNext: commit/PR Pulumi.dev.yaml and deploy dev%b\n" "${DIM}" "${NORMAL}" "${BOLD}" "${NORMAL}"
  printf "%b│%b  %bpulumi up --stack dev%b\n" "${DIM}" "${NORMAL}" "${CYAN}" "${NORMAL}"
}

read_device_login_outputs() {
  read_device_login_outputs_json=$(pulumi stack output --stack dev --json) \
    || die "Could not read Pulumi dev stack outputs; run './scripts/bootstrap.sh' and 'pulumi up --stack dev' first"
  if ! printf '%s\n' "${read_device_login_outputs_json}" \
    | jq -e '[.DeviceLoginTrustAnchorArn, .DeviceLoginProfileArn, .DeviceLoginRoleArn] | all(type == "string" and test("\\Aarn:aws:[A-Za-z0-9:/_.-]+\\z"))' > /dev/null; then
    die "Missing or invalid DeviceLogin* ARN outputs on Pulumi dev stack; run './scripts/bootstrap.sh' and 'pulumi up --stack dev' first"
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
  ensure_device_allowlisted_config_updated=false

  if ! printf '%s\n' "${ensure_device_allowlisted_current_json}" \
    | jq -e --arg name "${ensure_device_allowlisted_name}" 'any(.[]; . == $name)' > /dev/null; then
    ensure_device_allowlisted_payload=$(printf '%s\n' "${ensure_device_allowlisted_current_json}" \
      | jq -c --arg name "${ensure_device_allowlisted_name}" '. + [$name] | {DeviceLoginDeviceNames: {value: tojson, objectValue: ., secret: false}}')
    pulumi config set-all --stack dev --json "${ensure_device_allowlisted_payload}"
    ensure_device_allowlisted_config_updated=true
  fi

  if printf '%s\n' "${ensure_device_allowlisted_outputs}" \
    | jq -e --arg name "${ensure_device_allowlisted_name}" '(.DeviceLoginDeviceNames // []) | any(.[]; . == $name)' > /dev/null; then
    if [ "${ensure_device_allowlisted_config_updated}" = true ]; then
      print_added "Pulumi dev DeviceLoginDeviceNames (${ensure_device_allowlisted_name})"
      printf "%b│%b  Commit/PR Pulumi.dev.yaml to keep '%s' in DeviceLoginDeviceNames\n" "${DIM}" "${NORMAL}" "${ensure_device_allowlisted_name}"
    else
      print_ok "Pulumi dev DeviceLoginDeviceNames (${ensure_device_allowlisted_name})"
    fi
    return 0
  fi

  pulumi up --stack dev \
    --target "urn:pulumi:dev::${PULUMI_PROJECT}::aws:iam/role:Role::DeviceLoginRole" \
    --target "urn:pulumi:dev::${PULUMI_PROJECT}::aws:rolesanywhere/profile:Profile::DeviceLoginProfile" \
    || die "Could not update dev device-login allowlist in AWS"

  print_added "Pulumi dev DeviceLoginDeviceNames (${ensure_device_allowlisted_name})"
  printf "%b│%b  Commit/PR Pulumi.dev.yaml to keep '%s' in DeviceLoginDeviceNames\n" "${DIM}" "${NORMAL}" "${ensure_device_allowlisted_name}"
}

ensure_device_certificate() {
  ensure_device_certificate_name=$1
  ensure_device_certificate_days=$2
  ensure_device_certificate_force=$3

  ensure_device_certificate_certificate="${DEVICE_LOGIN_DIR}/${ensure_device_certificate_name}.pem"
  ensure_device_certificate_key="${DEVICE_LOGIN_DIR}/${ensure_device_certificate_name}.key"

  ensure_openssl_mldsa
  mkdir -p "${DEVICE_LOGIN_DIR}"
  chmod 700 "${DEVICE_LOGIN_DIR}"
  DEVICE_LOGIN_TEMP_DIR=$(mktemp -d "${DEVICE_LOGIN_DIR}/.tmp.XXXXXX")

  pulumi config get --stack dev DeviceLoginCaCertificate > "${DEVICE_LOGIN_TEMP_DIR}/ca.pem" \
    || die "Missing DeviceLoginCaCertificate in Pulumi.dev.yaml; run './scripts/bootstrap.sh' first"

  if [ "${ensure_device_certificate_force}" != true ] \
    && [ -f "${ensure_device_certificate_certificate}" ] \
    && [ -f "${ensure_device_certificate_key}" ] \
    && openssl verify -trusted "${DEVICE_LOGIN_TEMP_DIR}/ca.pem" "${ensure_device_certificate_certificate}" > /dev/null 2>&1 \
    && openssl x509 -checkend "${DEVICE_LOGIN_RENEW_WINDOW_SECONDS}" -noout -in "${ensure_device_certificate_certificate}" > /dev/null 2>&1; then
    ensure_device_certificate_subject=$(
      openssl x509 -noout -subject -nameopt RFC2253 -in "${ensure_device_certificate_certificate}" 2> /dev/null \
        | sed -n 's/^subject=[[:space:]]*//p'
    )
    if [ "${ensure_device_certificate_subject}" = "CN=${ensure_device_certificate_name}" ]; then
      remove_device_login_temp_dir
      print_ok "Device certificate ${ensure_device_certificate_name} (${ensure_device_certificate_certificate})"
      return 0
    fi
  fi

  DEVICE_LOGIN_SSO_USED=true
  if ! aws sts get-caller-identity --profile pandoks-production > /dev/null 2>&1; then
    if ! aws sts get-caller-identity --profile pandoks-dev > /dev/null 2>&1; then
      run_device_login "AWS SSO" pnpm sso --profile pandoks-production
    fi
    aws sts get-caller-identity --profile pandoks-production > /dev/null 2>&1 \
      || die "Issuing a device certificate requires admin SSO access on pandoks-production"
  fi
  verify_aws_account production pandoks-production

  ensure_device_certificate_ca_key=$(aws ssm get-parameter \
    --profile pandoks-production \
    --region "${PULUMI_AWS_REGION}" \
    --name "${SSM_DEVICE_LOGIN_CA_KEY_NAME}" \
    --with-decryption \
    --query Parameter.Value \
    --output text) \
    || die "Could not read ${SSM_DEVICE_LOGIN_CA_KEY_NAME} from pandoks-production SSM (run './scripts/bootstrap.sh' first)"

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
  printf '%s\n' "${ensure_device_certificate_ca_key}" | run_openssl x509 -req \
    -in "${DEVICE_LOGIN_TEMP_DIR}/device.csr" \
    -CA "${DEVICE_LOGIN_TEMP_DIR}/ca.pem" \
    -CAkey /dev/stdin \
    -days "${ensure_device_certificate_days}" \
    -extfile "${DEVICE_LOGIN_TEMP_DIR}/device.cnf" \
    -extensions v3_device \
    -out "${DEVICE_LOGIN_TEMP_DIR}/device.pem"
  ensure_device_certificate_ca_key=''
  mv "${DEVICE_LOGIN_TEMP_DIR}/device.key" "${ensure_device_certificate_key}"
  mv "${DEVICE_LOGIN_TEMP_DIR}/device.pem" "${ensure_device_certificate_certificate}"
  remove_device_login_temp_dir

  print_added "Device certificate ${ensure_device_certificate_name} (${ensure_device_certificate_days}d, ${ensure_device_certificate_certificate})"
}

ensure_device_login_profile() {
  ensure_device_login_profile_name=$1
  ensure_device_login_profile_outputs=$2

  ensure_device_login_profile_trust_anchor_arn=$(
    printf '%s\n' "${ensure_device_login_profile_outputs}" \
      | jq -r '.DeviceLoginTrustAnchorArn'
  )
  ensure_device_login_profile_profile_arn=$(
    printf '%s\n' "${ensure_device_login_profile_outputs}" \
      | jq -r '.DeviceLoginProfileArn'
  )
  ensure_device_login_profile_role_arn=$(
    printf '%s\n' "${ensure_device_login_profile_outputs}" \
      | jq -r '.DeviceLoginRoleArn'
  )

  ensure_device_login_profile_credential_process=$(
    printf '%s' \
      "aws_signing_helper credential-process" \
      " --certificate \"${DEVICE_LOGIN_DIR}/${ensure_device_login_profile_name}.pem\"" \
      " --private-key \"${DEVICE_LOGIN_DIR}/${ensure_device_login_profile_name}.key\"" \
      " --trust-anchor-arn ${ensure_device_login_profile_trust_anchor_arn}" \
      " --profile-arn ${ensure_device_login_profile_profile_arn}" \
      " --role-arn ${ensure_device_login_profile_role_arn}"
  )

  ensure_device_login_profile_content=$(
    cat << EOF
[${ensure_device_login_profile_name}]
region = ${PULUMI_AWS_REGION}
credential_process = ${ensure_device_login_profile_credential_process}
EOF
  )

  if [ -f "${AWS_SHARED_CREDENTIALS_FILE}" ] \
    && [ "$(cat "${AWS_SHARED_CREDENTIALS_FILE}")" = "${ensure_device_login_profile_content}" ]; then
    print_ok "AWS profile ${ensure_device_login_profile_name} (${AWS_SHARED_CREDENTIALS_FILE})"
  else
    printf '%s\n' "${ensure_device_login_profile_content}" > "${AWS_SHARED_CREDENTIALS_FILE}"
    print_added "AWS profile ${ensure_device_login_profile_name} (${AWS_SHARED_CREDENTIALS_FILE})"
  fi
}

ensure_device_login_default_profile() {
  ensure_device_login_default_profile_name=$1

  if [ -f "${DEVICE_LOGIN_PROFILE_FILE}" ] \
    && [ "$(cat "${DEVICE_LOGIN_PROFILE_FILE}")" = "${ensure_device_login_default_profile_name}" ]; then
    print_ok "Default AWS profile ${ensure_device_login_default_profile_name} (${DEVICE_LOGIN_PROFILE_FILE})"
  else
    printf '%s\n' "${ensure_device_login_default_profile_name}" > "${DEVICE_LOGIN_PROFILE_FILE}"
    print_added "Default AWS profile ${ensure_device_login_default_profile_name} (${DEVICE_LOGIN_PROFILE_FILE})"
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
  until verify_device_login_arn=$(aws sts get-caller-identity --profile "${verify_device_login_profile}" --query Arn --output text); do
    [ "${verify_device_login_attempt}" -lt "${verify_device_login_max_attempts}" ] \
      || die "AWS device login verification failed for profile '${verify_device_login_profile}'"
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
