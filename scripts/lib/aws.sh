# shellcheck shell=sh

read_pulumi_config() {
  PULUMI_PROJECT=$(sed -n 's/^name: //p' Pulumi.yaml)
  PULUMI_BACKEND=$(sed -n '/^backend:$/{n;s|^  url: ||p;}' Pulumi.yaml)
  PULUMI_BUCKET=$(printf '%s\n' "${PULUMI_BACKEND}" | sed -n 's|^s3://\([^?]*\)?.*|\1|p')
  PULUMI_CLOUDFLARE_ACCOUNT_ID=$(printf '%s\n' "${PULUMI_BACKEND}" | sed -n 's|.*endpoint=\([0-9a-f]*\)\.r2\.cloudflarestorage\.com.*|\1|p')
  PULUMI_AWS_REGION=$(sed -n '/^  aws:region:$/{n;s|^    value: ||p;}' Pulumi.yaml)
  [ -n "${PULUMI_PROJECT}" ] && [ -n "${PULUMI_BUCKET}" ] && [ -n "${PULUMI_CLOUDFLARE_ACCOUNT_ID}" ] && [ -n "${PULUMI_AWS_REGION}" ] \
    || die "Could not read the project, bucket, Cloudflare account and AWS region from Pulumi.yaml"
}

read_pulumi_allowed_account_id() {
  read_pulumi_allowed_account_id_file="Pulumi.$1.yaml"
  [ -f "${read_pulumi_allowed_account_id_file}" ] || die "Missing ${read_pulumi_allowed_account_id_file}"
  sed -n "/^  aws:allowedAccountIds:$/{n;s/^    - ['\"]*\\([0-9]*\\)['\"]*$/\\1/p;}" "${read_pulumi_allowed_account_id_file}"
}

ensure_aws_login() {
  if aws sts get-caller-identity > /dev/null 2>&1; then
    print_ok "AWS login"
  else
    run_device_login "AWS SSO" pnpm sso
    print_added "AWS login"
  fi
}

verify_aws_account() {
  verify_aws_account_stack=$1
  verify_aws_account_profile=${2:-}
  verify_aws_account_expected=$(read_pulumi_allowed_account_id "${verify_aws_account_stack}")
  [ -n "${verify_aws_account_expected}" ] || die "Could not read aws:allowedAccountIds from Pulumi.${verify_aws_account_stack}.yaml"
  if [ -n "${verify_aws_account_profile}" ]; then
    verify_aws_account_actual=$(aws sts get-caller-identity --profile "${verify_aws_account_profile}" --query Account --output text)
  else
    verify_aws_account_actual=$(aws sts get-caller-identity --query Account --output text)
  fi
  [ "${verify_aws_account_actual}" = "${verify_aws_account_expected}" ] \
    || die "AWS profile '${verify_aws_account_profile:-${AWS_PROFILE:-default}}' is account ${verify_aws_account_actual}, expected ${verify_aws_account_expected} (${verify_aws_account_stack})"
  print_ok "AWS account ${verify_aws_account_actual} (${verify_aws_account_stack})"
}
