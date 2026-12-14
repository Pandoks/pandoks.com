#!/bin/sh

set -eu

device='CPU'
if [ $# -eq 1 ] && [ "$1" = '--gpu' ]; then
  device='CUDA'
elif [ $# -ne 0 ]; then
  printf 'sandbox-blender: usage: sandbox-blender [--gpu]\n' >&2
  exit 2
fi

: "${RUN_INPUT:?Missing RUN_INPUT}"
: "${RUN_OUTPUT:?Missing RUN_OUTPUT}"

if [ ! -s "${RUN_INPUT}" ]; then
  printf 'sandbox-blender: empty input\n' >&2
  exit 1
fi

magic=$(od -An -tx1 -N 7 "${RUN_INPUT}" | tr -d '[:space:]')
case "${magic}" in
  424c454e444552* | 28b52ffd* | 1f8b*)
    blender --background --factory-startup --disable-autoexec --threads 2 \
      "${RUN_INPUT}" \
      --engine CYCLES --render-format PNG --use-extension 0 \
      --render-output "${RUN_OUTPUT}-####" --render-frame 1 \
      -- --cycles-device "${device}"
    mv "${RUN_OUTPUT}-0001" "${RUN_OUTPUT}"
    ;;
  *)
    if [ "${device}" = 'CUDA' ]; then
      printf 'sandbox-blender: --gpu only accepts .blend input\n' >&2
      exit 1
    fi
    blender --background --factory-startup --threads 2 \
      --python-exit-code 1 --python "${RUN_INPUT}" \
      -- --cycles-device CPU
    if [ ! -e "${RUN_OUTPUT}" ] && [ ! -L "${RUN_OUTPUT}" ] \
      && [ ! -L "${RUN_OUTPUT}.png" ] && [ -f "${RUN_OUTPUT}.png" ]; then
      mv "${RUN_OUTPUT}.png" "${RUN_OUTPUT}"
    fi
    ;;
esac
