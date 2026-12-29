# shellcheck shell=sh

usage() {
  printf "%bUsage:%b %s <command> [subcommand] [options]\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Manage k3d clusters and deploy k3s applications.\n\n" >&2

  printf "%bCommands:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %bk3d%b             Manage local k3d cluster and dependencies\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Subcommands: up, down, start, stop, restart, deps\n\n" >&2

  printf "  %bdeploy%b          Deploy environment overlay to cluster\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Usage: deploy <local|dev|prod> [--bootstrap] [--dry-run]\n\n" >&2

  printf "Run '%s <command> --help' for more information on a command.\n\n" "$0" >&2

  exit "${1:-0}"
}

usage_k3d() {
  printf "%bUsage:%b %s k3d <subcommand>\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Manage local k3d cluster and dependencies.\n\n" >&2

  printf "%bSubcommands:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %bup%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Create k3d cluster with 3 servers and 3 agents\n" >&2
  printf "      (attaches to pandoks-net docker network)\n\n" >&2

  printf "  %bdown%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Delete k3d cluster\n\n" >&2

  printf "  %bstart%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Start stopped k3d cluster\n\n" >&2

  printf "  %bstop%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Stop running k3d cluster\n\n" >&2

  printf "  %brestart%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Restart k3d cluster\n\n" >&2

  printf "  %bdeps%b <up|down|destroy|restart>\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Manage docker compose dependencies\n\n" >&2

  printf "%bExamples:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %s k3d deps up\n" "$0" >&2
  printf "  %s k3d up\n" "$0" >&2
  printf "  %s k3d stop && %s k3d start\n\n" "$0" "$0" >&2

  exit "${1:-0}"
}

usage_deps() {
  printf "%bUsage:%b %s deps <subcommand>\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Manage docker compose dependencies.\n\n" >&2

  printf "%bSubcommands:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %bup%b         Start docker compose dependencies\n" "${GREEN}" "${NORMAL}" >&2
  printf "  %bdown%b       Stop docker compose dependencies\n" "${GREEN}" "${NORMAL}" >&2
  printf "  %bdestroy%b    Stop docker compose dependencies and delete their volumes\n" "${GREEN}" "${NORMAL}" >&2
  printf "  %brestart%b    Restart docker compose dependencies\n\n" "${GREEN}" "${NORMAL}" >&2

  printf "%bExamples:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %s k3d deps up\n" "$0" >&2
  printf "  %s k3d deps down\n\n" "$0" >&2

  exit "${1:-0}"
}

usage_deploy() {
  printf "%bUsage:%b %s deploy <local|dev|prod> [options]\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Render with Kustomize and apply to the selected kubectl context.\n\n" >&2

  printf "%bEnvironments:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %blocal%b      Local k3d cluster with images and charts from local-registry:5000\n" "${GREEN}" "${NORMAL}" >&2
  printf "  %bdev%b        Dev cluster with pinned GHCR images and charts\n" "${GREEN}" "${NORMAL}" >&2
  printf "  %bprod%b       Production cluster with pinned GHCR images and charts\n\n" "${GREEN}" "${NORMAL}" >&2

  printf "%bOptions:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %b--bootstrap%b\n" "${YELLOW}" "${NORMAL}" >&2
  printf "      Apply the bootstrap kustomize path (k3s/bootstrap/<env>) instead of\n" >&2
  printf "      the overlay (k3s/overlays/<env>). Installs helm charts / CRD providers\n" >&2
  printf "      and waits for CRDs. Run this first on a fresh cluster, then run deploy\n" >&2
  printf "      again without --bootstrap to apply the overlay.\n\n" >&2
  printf "  %b--dry-run%b\n" "${YELLOW}" "${NORMAL}" >&2
  printf "      Show rendered YAML without applying to cluster\n\n" >&2
  printf "  %b--kubeconfig%b <PATH>\n" "${YELLOW}" "${NORMAL}" >&2
  printf "      Kubeconfig file for kubectl operations\n\n" >&2
  printf "  %b--quiet%b, %b-q%b\n" "${YELLOW}" "${NORMAL}" "${YELLOW}" "${NORMAL}" >&2
  printf "      Hide info logs and the dry-run heading. Prompts and errors remain visible.\n\n" >&2

  printf "%bExamples:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  # First-time cluster setup (bootstrap, then overlay):\n" >&2
  printf "  %s deploy dev --bootstrap\n" "$0" >&2
  printf "  %s deploy dev\n\n" "$0" >&2
  printf "  # Regular deployments:\n" >&2
  printf "  %s deploy dev\n" "$0" >&2
  printf "  %s deploy dev --dry-run --quiet\n\n" "$0" >&2

  exit "${1:-0}"
}
