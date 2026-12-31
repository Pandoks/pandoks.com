# shellcheck shell=sh

readonly WORKSPACE_RECOVERY_DIR="${HOME}/.pandoks/workspace-recovery"
readonly WORKSPACE_ARCHIVE='workspace.tar'
readonly WORKSPACE_WATCH_INTERVAL_S=900

workspace_restic() {
  restic --repo "${WORKSPACE_RECOVERY_DIR}/repository" \
    --password-file "${WORKSPACE_RECOVERY_DIR}/password" --no-cache "$@"
}

workspace_check_alias() {
  case "$1" in
    '' | [!A-Za-z0-9]* | *[!A-Za-z0-9._-]*) die "Invalid SSH alias '$1'" ;;
  esac
}

workspace_save() {
  # NOTE: tar exits 1 when a file changes while it is read, which is normal in a live workspace.
  # shellcheck disable=SC2016 # expands in the workspace
  workspace_restic backup --host "$1" --stdin-filename "${WORKSPACE_ARCHIVE}" --stdin-from-command -- \
    ssh -T -o BatchMode=yes -o ConnectTimeout=30 -o ServerAliveInterval=15 "$1" '
      cd / && entries=$(find workspace home/sandbox -mindepth 1 -maxdepth 1) || exit 1
      [ -n "${entries}" ] || { echo "Workspace has no files to save" >&2; exit 1; }
      find workspace home/sandbox -mindepth 1 -maxdepth 1 -print0 | tar --null -T - -cf -
      [ $? -le 1 ]'
}

workspace_restore() {
  # NOTE: a dropped connection kills restic before it can unlock, and a stale lock blocks pruning.
  # shellcheck disable=SC2016 # expands in the workspace
  workspace_restore_dump_status=$({
    {
      if workspace_restic dump --no-lock "$1" "${WORKSPACE_ARCHIVE}"; then echo 0 >&3; else echo 1 >&3; fi
    } | ssh -T -o ServerAliveInterval=15 "$2" '
      cd / && entries=$(find workspace home/sandbox -mindepth 1 -maxdepth 1) || exit 1
      [ -z "${entries}" ] || { echo "Workspace already has files" >&2; exit 1; }
      tar -xpf -' >&2
  } 3>&1) && [ "${workspace_restore_dump_status}" = 0 ]
}

cmd_workspace_init() {
  [ $# -eq 0 ] || usage_workspace 1
  mkdir -p "${HOME}/.pandoks"
  mkdir -m 700 "${WORKSPACE_RECOVERY_DIR}"
  (
    umask 077
    dd if=/dev/urandom bs=32 count=1 2> /dev/null | od -An -tx1 | tr -d '[:space:]' \
      > "${WORKSPACE_RECOVERY_DIR}/password"
  )
  workspace_restic init
  log_warn "Copy ${WORKSPACE_RECOVERY_DIR}/password to your password manager. Snapshots can't be read without it."
}

cmd_workspace_save() {
  [ $# -eq 1 ] || usage_workspace 1
  workspace_check_alias "$1"
  workspace_save "$1"
}

cmd_workspace_watch() {
  [ $# -eq 1 ] || usage_workspace 1
  workspace_check_alias "$1"
  # NOTE: restic handles Ctrl-C and exits normally, so without a trap the loop would keep going.
  trap 'exit 130' INT
  while :; do
    workspace_save "$1" || log_error "Save failed at $(date). Earlier snapshots are unchanged."
    sleep "${WORKSPACE_WATCH_INTERVAL_S}"
  done
}

cmd_workspace_list() {
  [ $# -eq 0 ] || usage_workspace 1
  workspace_restic snapshots
}

cmd_workspace_restore() {
  [ $# -eq 2 ] || usage_workspace 1
  case "$1" in
    *[!0-9a-f]* | '') die "Invalid snapshot '$1' (use an ID from 'workspace list')" ;;
  esac
  workspace_check_alias "$2"
  workspace_restore "$1" "$2" \
    || die "Restore to '$2' failed. Create another new workspace and restore there."
  log_ok "Restored $1 to $2"
}

cmd_workspace() {
  [ $# -ge 1 ] || usage_workspace 1
  cmd="$1"
  shift

  case "${cmd}" in
    help | --help | -h) usage_workspace ;;
    init | save | watch | list | restore) ;;
    *)
      log_error "Unknown workspace subcommand '${cmd}'"
      usage_workspace 1
      ;;
  esac
  command -v restic > /dev/null 2>&1 || die "restic is required: https://restic.readthedocs.io/en/stable/020_installation.html"
  "cmd_workspace_${cmd}" "$@"
}
