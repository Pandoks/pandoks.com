#!/bin/sh

set -eu

readonly DISPLAY_DIR='/tmp/display'
readonly VNC_SOCKET="${DISPLAY_DIR}/vnc.sock"
readonly PID_FILE="${DISPLAY_DIR}/xvnc.pid"
export DISPLAY=':1'

die() {
  printf 'workspace-display: %s\n' "$1" >&2
  exit "${2:-1}"
}

server_pid() {
  read -r server_pid_value 2> /dev/null < "${PID_FILE}" || return 1
  server_pid_exe=$(readlink "/proc/${server_pid_value}/exe") || return 1
  [ "${server_pid_exe}" = "$(readlink -f "$(command -v Xtigervnc)")" ] || return 1
  grep -Fqxz -- "${VNC_SOCKET}" "/proc/${server_pid_value}/cmdline" 2> /dev/null || return 1
  printf '%s\n' "${server_pid_value}"
}

start_server() {
  if xdotool getdisplaygeometry > /dev/null 2>&1; then
    die "display ${DISPLAY} belongs to another X server"
  fi
  # NOTE: /tmp outlives container restarts, so an unrelated process can now have this PID.
  rm -f "${PID_FILE}"

  # Xtigervnc writes the display number once it accepts clients and closes the pipe if it fails.
  start_server_ready=$(
    setsid Xtigervnc "${DISPLAY}" -geometry 1280x800 -depth 24 -nolisten tcp -nolisten local \
      -rfbport -1 -rfbunixpath "${VNC_SOCKET}" -rfbunixmode 0600 -SecurityTypes None \
      -AlwaysShared -AcceptSetDesktopSize=0 -AcceptCutText=0 -SendCutText=0 -displayfd 3 \
      3>&1 > "${DISPLAY_DIR}/xvnc.log" 2>&1 < /dev/null 9>&- &
    printf '%s\n' "$!" > "${PID_FILE}"
  )
  [ -n "${start_server_ready}" ] || die "Xtigervnc failed, see ${DISPLAY_DIR}/xvnc.log"
}

case "$#:${1:-}" in
  1:start | 1:stop) ;;
  *) die 'usage: workspace-display <start|stop>' 2 ;;
esac

mkdir -p "${DISPLAY_DIR}"
chmod 0700 "${DISPLAY_DIR}"
exec 9> "${DISPLAY_DIR}/lock"
flock 9

if [ "$1" = start ]; then
  server_pid > /dev/null || start_server
  # Openbox exits by itself when one already manages the display.
  setsid openbox >> "${DISPLAY_DIR}/openbox.log" 2>&1 < /dev/null 9>&- &
elif pid=$(server_pid); then
  kill "${pid}" 2> /dev/null || ! server_pid > /dev/null || die "cannot stop Xtigervnc ${pid}"
  while server_pid > /dev/null; do
    sleep 0.1
  done
fi
