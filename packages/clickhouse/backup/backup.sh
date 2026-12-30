#!/bin/sh

set -eu

for v in \
  CLUSTER_NAME \
  NAMESPACE \
  CLICKHOUSE_CLIENT_PASSWORD \
  BACKUP_BUCKET \
  BACKUP_PATH \
  BACKUP_TYPE \
  S3_REGION \
  S3_ENDPOINT \
  S3_ACCESS_KEY \
  S3_SECRET_KEY \
  RETENTION; do
  eval ": \${$v:?Missing $v}"
done

clickhouse_host="clickhouse-${CLUSTER_NAME}.${NAMESPACE}.svc.cluster.local"

clean_backup_path="${BACKUP_PATH#/}"
clean_backup_path="${clean_backup_path%/}"
[ -n "${clean_backup_path}" ] && clean_backup_path="/${clean_backup_path}"
base_url="${S3_ENDPOINT}/${BACKUP_BUCKET}${clean_backup_path}"

rclone_cmd() {
  rclone \
    --s3-provider Other \
    --s3-region "${S3_REGION}" \
    --s3-endpoint "${S3_ENDPOINT}" \
    --s3-access-key-id "${S3_ACCESS_KEY}" \
    --s3-secret-access-key "${S3_SECRET_KEY}" \
    --s3-force-path-style=true \
    "$@"
}

backup_root=":s3:${BACKUP_BUCKET}${clean_backup_path}"

# NOTE: ClickHouse writes .backup last, so an interrupted backup doesn't have one
completed_backups() {
  rclone_cmd lsf --recursive --files-only --include "/*/.backup" "${backup_root}/$1/"
}

base_backup_url=""
settings=""
if [ "${BACKUP_TYPE}" != "full" ]; then
  echo "Getting backup base for ${BACKUP_TYPE} backup..."
  base_backup_type="full"
  if [ "${BACKUP_TYPE}" = "incr" ]; then
    base_backup_type="diff"
  fi

  completed_bases=$(completed_backups "${base_backup_type}")
  base_backup=$(printf '%s\n' "${completed_bases}" | sort | tail -n 1)

  if [ -n "${base_backup}" ]; then
    base_backup_url="${base_url}/${base_backup_type}/${base_backup%/.backup}"
    echo "Found ${base_backup_type} base backup at ${base_backup_url}"
    settings="SETTINGS base_backup = S3({base_backup_url:String}, {s3_access_key:String}, {s3_secret_key:String}),
                use_same_password_for_base_backup = 1"
  else
    echo "No ${base_backup_type} base backup exists yet; running full backup instead"
  fi
fi

echo "Running ${BACKUP_TYPE} backup..."
timestamp="$(date -u +"%Y%m%dT%H%M%SZ")"
clickhouse-client \
  --host "${clickhouse_host}" \
  --user user \
  --password "${CLICKHOUSE_CLIENT_PASSWORD}" \
  --param_backup_url="${base_url}/${BACKUP_TYPE}/${timestamp}" \
  --param_base_backup_url="${base_backup_url}" \
  --param_s3_access_key="${S3_ACCESS_KEY}" \
  --param_s3_secret_key="${S3_SECRET_KEY}" \
  --query "BACKUP ALL EXCEPT DATABASES system, INFORMATION_SCHEMA, information_schema
               ON CLUSTER '${CLUSTER_NAME}'
               TO S3({backup_url:String}, {s3_access_key:String}, {s3_secret_key:String})
           ${settings}"
echo "✓ Backup complete"

echo "Cleaning up old backups..."
if ! completed=$(completed_backups "${BACKUP_TYPE}") \
  || ! entries=$(rclone_cmd lsf --dirs-only "${backup_root}/${BACKUP_TYPE}/") \
  || ! dependents=$(rclone_cmd cat --head 4096 --include "/{diff,incr}/*/.backup" "${backup_root}/"); then
  echo "⚠️  Failed to read existing backups; skipping retention cleanup"
  exit 0
fi

oldest_kept=$(printf '%s\n' "${completed}" | sort -r | sed -n "${RETENTION}s#/.backup##p")
printf '%s\n' "${entries}" | awk -v oldest_kept="${oldest_kept}" 'NF && $0 < oldest_kept' | while IFS= read -r entry; do
  victim="${BACKUP_TYPE}/${entry%/}"
  case "${dependents}" in
    *"/${victim}"*)
      echo "Keeping ${victim}; a newer backup is based on it"
      ;;
    *)
      echo "Deleting ${victim}"
      rclone_cmd purge "${backup_root}/${victim}" > /dev/null 2>&1 \
        || rclone_cmd delete --rmdirs "${backup_root}/${victim}"
      ;;
  esac
done
echo "✓ Backup cleanup complete"
