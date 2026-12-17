#!/usr/bin/env bash
# shellcheck shell=bash
set -euo pipefail

script_dir=$(dirname "$0")
. "${script_dir}/../lib/font.sh"
. "${script_dir}/../lib/log.sh"

[[ $# == 4 ]] || die "Usage: $0 <artifacts> <built images> <built charts> <previous release SHA or empty>"
artifacts=$1
built_images=" $2 "
built_charts=" $3 "
previous=$4
target=deploy/production

if [[ -n ${previous} ]]; then
  git fetch --depth=1 origin "${previous}"
fi

component=k3s/components/images/kustomization.yaml
names=$(yq -e '.images[].name' "${component}")
pins=()
while IFS= read -r name; do
  image=${name##*/}
  if [[ ${built_images} == *" ${image} "* ]]; then
    pin=$(cat "${artifacts}/${image}.txt")
  elif [[ -n ${previous} ]]; then
    digest=$(git show "${previous}:${component}" | NAME=${name} yq -e '.images[] | select(.name == strenv(NAME)) | .digest')
    pin="${name}@${digest}"
  else
    die "${image} was neither built nor pinned by a previous release. Rerun all jobs."
  fi
  [[ ${pin%@*} == "${name}" && ${pin#*@} =~ ^sha256:[a-f0-9]{64}$ ]] || die "Invalid image pin for ${name}."
  pins+=("${pin}")
done <<< "${names}"
(cd k3s/components/images && kustomize edit set image "${pins[@]}")

for chart in postgres valkey clickhouse; do
  metadata="packages/${chart}/chart/Chart.yaml"
  if [[ ${built_charts} == *" ${chart} "* ]]; then
    version=$(cat "${artifacts}/${chart}.version")
    attempt=${version##*.}
    [[ ${version%.*} == "0.0.0-ci.${GITHUB_RUN_ID}" && ${attempt} =~ ^[1-9][0-9]*$ && ${attempt} -le ${GITHUB_RUN_ATTEMPT} ]] \
      || die "Chart ${chart} version mismatch. Rerun all jobs."
  elif [[ -n ${previous} ]]; then
    version=$(git show "${previous}:${metadata}" | yq -e .version)
  else
    die "Chart ${chart} was neither built nor pinned by a previous release. Rerun all jobs."
  fi

  export CHART_REF="oci://ghcr.io/pandoks/charts/${chart}" VERSION="${version}"
  yq -i '.version = strenv(VERSION)' "${metadata}"
  manifests=$(git grep -l -F "${CHART_REF}" -- 'apps/*.yaml' 'k3s/*.yaml') \
    || die "Could not find a HelmChart manifest for ${CHART_REF}."
  while IFS= read -r manifest; do
    yq -i '(select(.kind == "HelmChart" and .spec.chart == strenv(CHART_REF)) | .spec.version) = strenv(VERSION)' "${manifest}"
  done <<< "${manifests}"
done
printf '%s\n' "${GITHUB_SHA}" > SOURCE_REVISION

git add k3s apps packages/*/chart/Chart.yaml SOURCE_REVISION
release=$(git -c user.name='github-actions[bot]' -c user.email='41898282+github-actions[bot]@users.noreply.github.com' \
  commit-tree "$(git write-tree)" ${previous:+-p "${previous}"} -m "Deploy ${GITHUB_SHA}")

current=$(git ls-remote origin refs/heads/main | cut -f1)
if [[ ${current} != "${GITHUB_SHA}" ]]; then
  echo 'A newer main revision exists. Skipping this build.'
  exit 0
fi
git push --force-with-lease="refs/heads/${target}:${previous}" origin "${release}:refs/heads/${target}"
printf 'revision=%s\n' "${release}" >> "${GITHUB_OUTPUT}"
printf 'Argo CD release: %s at %s (source %s).\n' "${target}" "${release}" "${GITHUB_SHA}" >> "${GITHUB_STEP_SUMMARY}"
