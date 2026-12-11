#!/bin/sh
# shellcheck shell=sh

set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname "$0")" && pwd)"
REPO_ROOT="${SCRIPT_DIR}/.."
readonly SCRIPT_DIR
readonly REPO_ROOT

. "${REPO_ROOT}/scripts/lib/font.sh"
. "${REPO_ROOT}/scripts/lib/log.sh"
. "${REPO_ROOT}/scripts/lib/prompt.sh"
. "${REPO_ROOT}/scripts/lib/ui.sh"
. "${REPO_ROOT}/scripts/lib/tools.sh"
. "${REPO_ROOT}/scripts/lib/aws.sh"
. "${REPO_ROOT}/scripts/lib/device.sh"

readonly KMS_PRODUCTION_ALIAS='pulumi-production'
readonly KMS_NONPRODUCTION_ALIAS='pulumi-nonproduction'
readonly SSM_READ_WRITE_NAME='/pulumi/r2-state-credentials'
readonly SSM_READ_ONLY_NAME='/pulumi/r2-state-read-credentials'
readonly GITHUB_OIDC_HOST='token.actions.githubusercontent.com'
readonly CI_ROLE_NAME='PandoksGithubActions'
readonly GCP_PRODUCTION_PROJECT='pandoks-prod'
readonly GCP_WIF_POOL='github'
readonly GCP_WIF_PROVIDER='github'
readonly GCP_CI_SA_ID='github-actions'

usage() {
  printf "%bUsage:%b %s\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Admin-only one-time bootstrap: sets up mise tools, pnpm deps, AWS member accounts, and GCP CI OIDC.\n\n" >&2

  printf "%bProvisions:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %bpandoks-production%b  R2 state bucket, KMS key, SSM R2 tokens, Pulumi production stack, CI OIDC role, GitHub vars\n" "${GREEN}" "${NORMAL}" >&2
  printf "  %bpandoks-dev%b         Nonproduction KMS key, SSM R2 token, Pulumi dev stack\n" "${GREEN}" "${NORMAL}" >&2
  printf "  %bpandoks-prod (GCP)%b  GitHub OIDC Workload Identity pool/provider, github-actions SA + IAM, GitHub vars\n" "${GREEN}" "${NORMAL}" >&2
  printf "  %bdevice-login%b        Root CA key (prod SSM) and cert (Pulumi.dev.yaml)\n\n" "${GREEN}" "${NORMAL}" >&2

  exit "${1:-0}"
}

ensure_github_login() {
  if gh auth status > /dev/null 2>&1; then
    print_ok "GitHub login"
  else
    run_device_login "GitHub" env BROWSER=true gh auth login --hostname github.com --git-protocol https --web --skip-ssh-key --scopes workflow
    print_added "GitHub login"
  fi
}

ensure_cloudflare_login() {
  ensure_cloudflare_login_account_id=$1

  if ensure_cloudflare_login_whoami=$(pnpm exec wrangler whoami --json 2> /dev/null); then
    print_ok "Cloudflare login"
  else
    run_device_login "Cloudflare" pnpm exec wrangler login --device --browser=false
    ensure_cloudflare_login_whoami=$(pnpm exec wrangler whoami --json)
    print_added "Cloudflare login"
  fi

  printf '%s\n' "${ensure_cloudflare_login_whoami}" \
    | jq -e --arg accountId "${ensure_cloudflare_login_account_id}" '.accounts[] | select(.id == $accountId)' > /dev/null \
    || die "Cloudflare logins don't include account ${ensure_cloudflare_login_account_id}; log in to it, or fix the endpoint in the backend.url line of Pulumi.yaml"
}

ensure_r2_bucket() {
  ensure_r2_bucket_name=$1
  ensure_r2_bucket_account_id=$2

  # NOTE: wrangler asks which account to use when several are logged in, so every call names one
  # TODO: lists only 20 buckets: https://github.com/cloudflare/workers-sdk/issues/15103
  ensure_r2_bucket_list=$(CLOUDFLARE_ACCOUNT_ID="${ensure_r2_bucket_account_id}" pnpm exec wrangler r2 bucket list)
  if printf '%s\n' "${ensure_r2_bucket_list}" | grep "^name: *${ensure_r2_bucket_name}\$" > /dev/null; then
    print_ok "R2 bucket ${ensure_r2_bucket_name}"
  else
    CLOUDFLARE_ACCOUNT_ID="${ensure_r2_bucket_account_id}" pnpm exec wrangler r2 bucket create "${ensure_r2_bucket_name}"
    print_added "R2 bucket ${ensure_r2_bucket_name}"
  fi
}

ensure_kms_alias() {
  ensure_kms_alias_name=$1
  ensure_kms_alias_region=$2
  ensure_kms_alias_description=$3

  ensure_kms_alias_count=$(aws kms list-aliases --region "${ensure_kms_alias_region}" --query "length(Aliases[?AliasName=='alias/${ensure_kms_alias_name}'])" --output json)
  if [ "${ensure_kms_alias_count}" -gt 0 ]; then
    print_ok "KMS alias/${ensure_kms_alias_name}"
  else
    ensure_kms_alias_key_id=$(aws kms create-key --region "${ensure_kms_alias_region}" --description "${ensure_kms_alias_description}" --query KeyMetadata.KeyId --output text)
    if ! aws kms create-alias --region "${ensure_kms_alias_region}" --alias-name "alias/${ensure_kms_alias_name}" --target-key-id "${ensure_kms_alias_key_id}"; then
      aws kms schedule-key-deletion --region "${ensure_kms_alias_region}" --key-id "${ensure_kms_alias_key_id}" --pending-window-in-days 7 > /dev/null
      die "Could not create alias/${ensure_kms_alias_name}; scheduled deletion of its new key ${ensure_kms_alias_key_id}"
    fi
    print_added "KMS alias/${ensure_kms_alias_name}"
  fi
}

ensure_r2_token_parameter() {
  ensure_r2_token_parameter_name=$1
  ensure_r2_token_parameter_kms_alias=$2
  ensure_r2_token_parameter_consumer=$3
  ensure_r2_token_parameter_permission=$4
  ensure_r2_token_parameter_region=$5
  ensure_r2_token_parameter_account_id=$6
  ensure_r2_token_parameter_bucket=$7

  # NOTE: describe instead of get-parameter --with-decryption, so checking never reads the token
  ensure_r2_token_parameter_count=$(aws ssm describe-parameters --region "${ensure_r2_token_parameter_region}" --parameter-filters "Key=Name,Option=Equals,Values=${ensure_r2_token_parameter_name}" --query 'length(Parameters)' --output json)
  if [ "${ensure_r2_token_parameter_count}" -gt 0 ]; then
    print_ok "SSM ${ensure_r2_token_parameter_name}"
  else
    printf "%b│%b\n" "${DIM}" "${NORMAL}" >&2
    printf "%b│%b  %bCreate an R2 API token for %s (%s · %s)%b\n" "${DIM}" "${NORMAL}" "${BOLD}" "${ensure_r2_token_parameter_consumer}" "${ensure_r2_token_parameter_permission}" "${ensure_r2_token_parameter_bucket}" "${NORMAL}" >&2
    printf "%b│%b  %bhttps://dash.cloudflare.com/%s/r2/api-tokens%b\n" "${DIM}" "${NORMAL}" "${CYAN}" "${ensure_r2_token_parameter_account_id}" "${NORMAL}" >&2
    ensure_r2_token_parameter_access_key_id=$(prompt_secret "$(printf "%b│%b  S3 Access Key ID: " "${DIM}" "${NORMAL}")")
    ensure_r2_token_parameter_secret=$(prompt_secret "$(printf "%b│%b  S3 Secret Access Key: " "${DIM}" "${NORMAL}")")
    printf "%b│%b\n" "${DIM}" "${NORMAL}" >&2
    if [ -z "${ensure_r2_token_parameter_access_key_id}" ] || [ -z "${ensure_r2_token_parameter_secret}" ]; then
      die "Access Key ID and Secret Access Key can't be empty"
    fi

    store_token_parameter "${ensure_r2_token_parameter_name}" "${ensure_r2_token_parameter_kms_alias}" "${ensure_r2_token_parameter_region}" "${ensure_r2_token_parameter_access_key_id}" "${ensure_r2_token_parameter_secret}"
    print_added "SSM ${ensure_r2_token_parameter_name}"
  fi
}

store_token_parameter() {
  store_token_parameter_name=$1
  store_token_parameter_kms_alias=$2
  store_token_parameter_region=$3
  store_token_parameter_access_key_id=$4
  store_token_parameter_secret=$5

  store_token_parameter_file=$(umask 077 && mktemp)
  printf '{"Version":1,"AccessKeyId":"%s","SecretAccessKey":"%s"}\n' "${store_token_parameter_access_key_id}" "${store_token_parameter_secret}" > "${store_token_parameter_file}"
  aws ssm put-parameter --region "${store_token_parameter_region}" --type SecureString --key-id "alias/${store_token_parameter_kms_alias}" --name "${store_token_parameter_name}" --value "file://${store_token_parameter_file}" > /dev/null
  rm -f "${store_token_parameter_file}"
}

ensure_pulumi_stack() {
  ensure_pulumi_stack_name=$1
  ensure_pulumi_stack_kms_alias=$2
  ensure_pulumi_stack_region=$3

  ensure_pulumi_stack_list=$(pulumi stack ls --json) \
    || die "Could not list Pulumi stacks"
  if printf '%s\n' "${ensure_pulumi_stack_list}" \
    | jq -e --arg name "${ensure_pulumi_stack_name}" 'any(.[]; .name == $name)' > /dev/null; then
    print_ok "Pulumi stack ${ensure_pulumi_stack_name}"
  else
    pulumi stack init "${ensure_pulumi_stack_name}" \
      --no-select \
      --secrets-provider "awskms://alias/${ensure_pulumi_stack_kms_alias}?region=${ensure_pulumi_stack_region}" \
      || die "Could not initialize Pulumi stack ${ensure_pulumi_stack_name}"
    print_added "Pulumi stack ${ensure_pulumi_stack_name}"
  fi
}

ensure_github_oidc_provider() {
  ensure_github_oidc_provider_count=$(aws iam list-open-id-connect-providers --query "length(OpenIDConnectProviderList[?ends_with(Arn, '${GITHUB_OIDC_HOST}')])" --output json)
  if [ "${ensure_github_oidc_provider_count}" -gt 0 ]; then
    print_ok "GitHub OIDC provider"
  else
    aws iam create-open-id-connect-provider --url "https://${GITHUB_OIDC_HOST}" --client-id-list sts.amazonaws.com > /dev/null
    print_added "GitHub OIDC provider"
  fi
}

ensure_github_role() {
  ensure_github_role_account_id=$1
  ensure_github_role_repo=$2

  ensure_github_role_count=$(aws iam list-roles --query "length(Roles[?RoleName=='${CI_ROLE_NAME}'])" --output json)
  if [ "${ensure_github_role_count}" -gt 0 ]; then
    print_ok "IAM role ${CI_ROLE_NAME}"
  else
    ensure_github_role_trust_policy=$(
      cat << EOF
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Effect": "Allow",
      "Principal": { "Federated": "arn:aws:iam::${ensure_github_role_account_id}:oidc-provider/${GITHUB_OIDC_HOST}" },
      "Action": "sts:AssumeRoleWithWebIdentity",
      "Condition": {
        "StringEquals": {
          "${GITHUB_OIDC_HOST}:aud": "sts.amazonaws.com",
          "${GITHUB_OIDC_HOST}:sub": [
            "repo:${ensure_github_role_repo}:environment:production",
            "repo:${ensure_github_role_repo}:ref:refs/heads/main"
          ]
        }
      }
    }
  ]
}
EOF
    )
    aws iam create-role --role-name "${CI_ROLE_NAME}" --assume-role-policy-document "${ensure_github_role_trust_policy}" > /dev/null
    print_added "IAM role ${CI_ROLE_NAME}"
  fi

  ensure_github_role_policy_count=$(aws iam list-attached-role-policies --role-name "${CI_ROLE_NAME}" --query "length(AttachedPolicies[?PolicyArn=='arn:aws:iam::aws:policy/AdministratorAccess'])" --output json)
  if [ "${ensure_github_role_policy_count}" -gt 0 ]; then
    print_ok "AdministratorAccess on ${CI_ROLE_NAME}"
  else
    aws iam attach-role-policy --role-name "${CI_ROLE_NAME}" --policy-arn arn:aws:iam::aws:policy/AdministratorAccess
    print_added "AdministratorAccess on ${CI_ROLE_NAME}"
  fi
}

ensure_github_variable() {
  ensure_github_variable_repo=$1
  ensure_github_variable_name=$2
  ensure_github_variable_value=$3

  ensure_github_variable_current=$(gh variable list --repo "${ensure_github_variable_repo}" --json name,value --jq ".[] | select(.name == \"${ensure_github_variable_name}\") | .value")
  if [ "${ensure_github_variable_current}" = "${ensure_github_variable_value}" ]; then
    print_ok "GitHub variable ${ensure_github_variable_name}"
  elif [ -n "${ensure_github_variable_current}" ]; then
    die "GitHub variable ${ensure_github_variable_name} is ${ensure_github_variable_current}, not ${ensure_github_variable_value}; check your AWS profile, or delete the variable to replace it"
  else
    gh variable set "${ensure_github_variable_name}" --repo "${ensure_github_variable_repo}" --body "${ensure_github_variable_value}"
    print_added "GitHub variable ${ensure_github_variable_name}"
  fi
}

cleanup_on_exit() {
  cleanup_device_login
  remove_device_login_temp_dir
  for cleanup_on_exit_file in "${ensure_mise_tools_log:-}" "${ensure_pnpm_dependencies_log:-}" "${store_token_parameter_file:-}"; do
    if [ -n "${cleanup_on_exit_file}" ]; then
      rm -f "${cleanup_on_exit_file}"
    fi
  done
  if [ -t 0 ]; then
    stty echo
  fi
}

bootstrap_prod() {
  AWS_PROFILE='pandoks-production'
  export AWS_PROFILE

  print_section "Production (pandoks-production)"
  ensure_aws_login
  verify_aws_account production
  ensure_github_login
  bootstrap_prod_repo=$(gh repo view --json nameWithOwner --jq .nameWithOwner)
  bootstrap_prod_aws_account_id=$(aws sts get-caller-identity --query Account --output text)
  ensure_github_variable "${bootstrap_prod_repo}" AWS_ROLE_ARN "arn:aws:iam::${bootstrap_prod_aws_account_id}:role/${CI_ROLE_NAME}"
  ensure_github_variable "${bootstrap_prod_repo}" AWS_REGION "${PULUMI_AWS_REGION}"
  ensure_cloudflare_login "${PULUMI_CLOUDFLARE_ACCOUNT_ID}"
  ensure_r2_bucket "${PULUMI_BUCKET}" "${PULUMI_CLOUDFLARE_ACCOUNT_ID}"
  ensure_kms_alias "${KMS_PRODUCTION_ALIAS}" "${PULUMI_AWS_REGION}" "Pulumi secrets for the production stack"
  ensure_r2_token_parameter "${SSM_READ_WRITE_NAME}" "${KMS_PRODUCTION_ALIAS}" "Pulumi (prod)" "Object Read & Write" "${PULUMI_AWS_REGION}" "${PULUMI_CLOUDFLARE_ACCOUNT_ID}" "${PULUMI_BUCKET}"
  ensure_r2_token_parameter "${SSM_READ_ONLY_NAME}" "${KMS_PRODUCTION_ALIAS}" "Argo CD" "Object Read only" "${PULUMI_AWS_REGION}" "${PULUMI_CLOUDFLARE_ACCOUNT_ID}" "${PULUMI_BUCKET}"
  ensure_pulumi_stack production "${KMS_PRODUCTION_ALIAS}" "${PULUMI_AWS_REGION}"
  ensure_github_oidc_provider
  ensure_github_role "${bootstrap_prod_aws_account_id}" "${bootstrap_prod_repo}"
}

bootstrap_dev() {
  AWS_PROFILE='pandoks-dev'
  export AWS_PROFILE

  print_section "Non-production (pandoks-dev)"
  ensure_aws_login
  verify_aws_account dev
  ensure_kms_alias "${KMS_NONPRODUCTION_ALIAS}" "${PULUMI_AWS_REGION}" "Pulumi secrets for non-production stacks"
  ensure_r2_token_parameter "${SSM_READ_WRITE_NAME}" "${KMS_NONPRODUCTION_ALIAS}" "Pulumi (dev)" "Object Read & Write" "${PULUMI_AWS_REGION}" "${PULUMI_CLOUDFLARE_ACCOUNT_ID}" "${PULUMI_BUCKET}"
  ensure_pulumi_stack dev "${KMS_NONPRODUCTION_ALIAS}" "${PULUMI_AWS_REGION}"
}

ensure_gcloud_login() {
  if [ -n "$(gcloud auth list --filter=status:ACTIVE --format='value(account)' 2> /dev/null)" ]; then
    print_ok "Google Cloud login"
  else
    gcloud auth login
    print_added "Google Cloud login"
  fi
}

ensure_gcp_apis() {
  ensure_gcp_apis_project=$1

  ensure_gcp_apis_enabled=$(gcloud services list --enabled --project "${ensure_gcp_apis_project}" --format='value(config.name)')
  ensure_gcp_apis_missing=''
  for ensure_gcp_apis_api in cloudresourcemanager.googleapis.com iam.googleapis.com iamcredentials.googleapis.com sts.googleapis.com; do
    if ! printf '%s\n' "${ensure_gcp_apis_enabled}" | grep -qx "${ensure_gcp_apis_api}"; then
      ensure_gcp_apis_missing="${ensure_gcp_apis_missing} ${ensure_gcp_apis_api}"
    fi
  done
  if [ -z "${ensure_gcp_apis_missing}" ]; then
    print_ok "GCP bootstrap APIs (${ensure_gcp_apis_project})"
  else
    # shellcheck disable=SC2086 # intentional word splitting over space-separated API names
    gcloud services enable ${ensure_gcp_apis_missing} --project "${ensure_gcp_apis_project}" > /dev/null
    print_added "GCP bootstrap APIs (${ensure_gcp_apis_project})"
  fi
}

ensure_gcp_wif_pool() {
  ensure_gcp_wif_pool_project=$1

  if gcloud iam workload-identity-pools describe "${GCP_WIF_POOL}" --project "${ensure_gcp_wif_pool_project}" --location global > /dev/null 2>&1; then
    print_ok "GCP Workload Identity pool ${GCP_WIF_POOL}"
  else
    gcloud iam workload-identity-pools create "${GCP_WIF_POOL}" --project "${ensure_gcp_wif_pool_project}" --location global > /dev/null
    print_added "GCP Workload Identity pool ${GCP_WIF_POOL}"
  fi
}

ensure_gcp_wif_provider() {
  ensure_gcp_wif_provider_project=$1
  ensure_gcp_wif_provider_repo=$2

  # NOTE: scoped strictly to the production environment, matching the AWS CI OIDC role
  ensure_gcp_wif_provider_condition="assertion.sub == 'repo:${ensure_gcp_wif_provider_repo}:environment:production'"
  if gcloud iam workload-identity-pools providers describe "${GCP_WIF_PROVIDER}" \
    --project "${ensure_gcp_wif_provider_project}" --location global --workload-identity-pool "${GCP_WIF_POOL}" > /dev/null 2>&1; then
    print_ok "GCP Workload Identity provider ${GCP_WIF_PROVIDER}"
  else
    gcloud iam workload-identity-pools providers create-oidc "${GCP_WIF_PROVIDER}" \
      --project "${ensure_gcp_wif_provider_project}" \
      --location global \
      --workload-identity-pool "${GCP_WIF_POOL}" \
      --issuer-uri "https://${GITHUB_OIDC_HOST}" \
      --attribute-mapping "google.subject=assertion.sub" \
      --attribute-condition "${ensure_gcp_wif_provider_condition}" > /dev/null
    print_added "GCP Workload Identity provider ${GCP_WIF_PROVIDER}"
  fi
}

ensure_gcp_service_account() {
  ensure_gcp_service_account_project=$1
  ensure_gcp_service_account_email="${GCP_CI_SA_ID}@${ensure_gcp_service_account_project}.iam.gserviceaccount.com"

  if gcloud iam service-accounts describe "${ensure_gcp_service_account_email}" --project "${ensure_gcp_service_account_project}" > /dev/null 2>&1; then
    print_ok "GCP service account ${ensure_gcp_service_account_email}"
  else
    gcloud iam service-accounts create "${GCP_CI_SA_ID}" --project "${ensure_gcp_service_account_project}" > /dev/null
    print_added "GCP service account ${ensure_gcp_service_account_email}"
  fi
}

ensure_gcp_project_role() {
  ensure_gcp_project_role_project=$1
  ensure_gcp_project_role_member=$2
  ensure_gcp_project_role_role=$3

  ensure_gcp_project_role_policy=$(gcloud projects get-iam-policy "${ensure_gcp_project_role_project}" --format=json)
  if printf '%s\n' "${ensure_gcp_project_role_policy}" \
    | jq -e --arg role "${ensure_gcp_project_role_role}" --arg member "${ensure_gcp_project_role_member}" \
      'any(.bindings[]?; .role == $role and .condition == null and ((.members // []) | index($member) != null))' > /dev/null; then
    print_ok "GCP role ${ensure_gcp_project_role_role}"
  else
    gcloud projects add-iam-policy-binding "${ensure_gcp_project_role_project}" \
      --member "${ensure_gcp_project_role_member}" \
      --role "${ensure_gcp_project_role_role}" \
      --condition=None > /dev/null
    print_added "GCP role ${ensure_gcp_project_role_role}"
  fi
}

ensure_gcp_wif_binding() {
  ensure_gcp_wif_binding_project=$1
  ensure_gcp_wif_binding_sa_email=$2
  ensure_gcp_wif_binding_member=$3

  ensure_gcp_wif_binding_policy=$(gcloud iam service-accounts get-iam-policy "${ensure_gcp_wif_binding_sa_email}" \
    --project "${ensure_gcp_wif_binding_project}" --format=json)
  if printf '%s\n' "${ensure_gcp_wif_binding_policy}" \
    | jq -e --arg member "${ensure_gcp_wif_binding_member}" \
      'any(.bindings[]?; .role == "roles/iam.workloadIdentityUser" and .condition == null and ((.members // []) | index($member) != null))' > /dev/null; then
    print_ok "GCP Workload Identity user binding"
  else
    gcloud iam service-accounts add-iam-policy-binding "${ensure_gcp_wif_binding_sa_email}" \
      --project "${ensure_gcp_wif_binding_project}" \
      --role roles/iam.workloadIdentityUser \
      --member "${ensure_gcp_wif_binding_member}" \
      --condition=None > /dev/null
    print_added "GCP Workload Identity user binding"
  fi
}

bootstrap_gcp() {
  bootstrap_gcp_repo=$(gh repo view --json nameWithOwner --jq .nameWithOwner)
  bootstrap_gcp_sa_email="${GCP_CI_SA_ID}@${GCP_PRODUCTION_PROJECT}.iam.gserviceaccount.com"

  print_section "Google Cloud (${GCP_PRODUCTION_PROJECT})"
  ensure_gcloud_login
  bootstrap_gcp_project_number=$(gcloud projects describe "${GCP_PRODUCTION_PROJECT}" --format='value(projectNumber)' 2> /dev/null) \
    || die "GCP project ${GCP_PRODUCTION_PROJECT} not found; create it at https://console.cloud.google.com/projectcreate"
  print_ok "GCP project ${GCP_PRODUCTION_PROJECT}"
  ensure_gcp_apis "${GCP_PRODUCTION_PROJECT}"
  ensure_gcp_wif_pool "${GCP_PRODUCTION_PROJECT}"
  ensure_gcp_wif_provider "${GCP_PRODUCTION_PROJECT}" "${bootstrap_gcp_repo}"
  ensure_gcp_service_account "${GCP_PRODUCTION_PROJECT}"

  # NOTE: least-privilege roles for infra/firebase.ts (APIs, Firebase app, push SA + key + FCM IAM)
  for bootstrap_gcp_role in \
    roles/serviceusage.serviceUsageAdmin \
    roles/firebase.admin \
    roles/iam.serviceAccountAdmin \
    roles/iam.serviceAccountKeyAdmin \
    roles/resourcemanager.projectIamAdmin; do
    ensure_gcp_project_role "${GCP_PRODUCTION_PROJECT}" "serviceAccount:${bootstrap_gcp_sa_email}" "${bootstrap_gcp_role}"
  done

  ensure_gcp_wif_binding "${GCP_PRODUCTION_PROJECT}" "${bootstrap_gcp_sa_email}" \
    "principal://iam.googleapis.com/projects/${bootstrap_gcp_project_number}/locations/global/workloadIdentityPools/${GCP_WIF_POOL}/subject/repo:${bootstrap_gcp_repo}:environment:production"

  bootstrap_gcp_provider_name=$(gcloud iam workload-identity-pools providers describe "${GCP_WIF_PROVIDER}" \
    --project "${GCP_PRODUCTION_PROJECT}" \
    --location global \
    --workload-identity-pool "${GCP_WIF_POOL}" \
    --format='value(name)')
  ensure_github_variable "${bootstrap_gcp_repo}" GCP_WORKLOAD_IDENTITY_PROVIDER "${bootstrap_gcp_provider_name}"
  ensure_github_variable "${bootstrap_gcp_repo}" GCP_SERVICE_ACCOUNT "${bootstrap_gcp_sa_email}"
}

main() {
  case "${1:-}" in
    '') ;;
    -h | --help)
      usage
      ;;
    *)
      die "Unknown argument: $1"
      ;;
  esac

  trap 'cleanup_on_exit' EXIT
  trap 'exit 130' HUP INT TERM
  cd "${REPO_ROOT}"

  read_pulumi_config
  print_banner "Pulumi Bootstrap" "${PULUMI_AWS_REGION} · ${PULUMI_BUCKET}"

  print_section "Toolchain & Dependencies"
  ensure_mise_tools
  ensure_pnpm_dependencies

  bootstrap_prod
  bootstrap_dev
  bootstrap_gcp

  print_section "Device Login"
  ensure_device_login_ca "${KMS_PRODUCTION_ALIAS}"

  print_footer "Bootstrap complete"
}

main "$@"
