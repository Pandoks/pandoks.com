# shellcheck shell=sh

usage() {
  printf "%bUsage:%b %s <command> [subcommand] [options]\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Manage k3d clusters and deploy k3s applications.\n\n" >&2

  printf "%bCommands:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %bk3d%b             Manage local k3d cluster and dependencies\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Subcommands: up, down, start, stop, restart, deps\n\n" >&2

  printf "  %bdeploy%b          Deploy environment overlay to cluster\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Usage: deploy <local|dev|prod> [--bootstrap] [--dry-run]\n\n" >&2

  printf "  %bsandbox%b         Manage isolated gVisor agent sandboxes\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Usage: sandbox <local|dev> <create|exec|run|tool|status|logs|list|delete>\n\n" >&2

  printf "  %bworkspace%b       Save SSH workspace files to this computer and recover them\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Usage: workspace <init|save|watch|list|restore>\n\n" >&2

  printf "Run '%s <command> --help' for more information on a command.\n\n" "$0" >&2

  exit "${1:-0}"
}

usage_k3d() {
  printf "%bUsage:%b %s k3d <subcommand>\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Manage local k3d cluster and dependencies.\n\n" >&2

  printf "%bSubcommands:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %bup%b [--skip-ardia]\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Create k3d cluster with 3 servers and 3 agents (agent-2 is the gVisor\n" >&2
  printf "      sandbox node; attaches to pandoks-net docker network). Builds Ardia's\n" >&2
  printf "      seccomp profile for agent-2 unless --skip-ardia is set, which leaves\n" >&2
  printf "      web workspaces and the ardia tool Pending.\n\n" >&2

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
  printf "Deploy environment overlay to cluster.\n\n" >&2
  printf "This command:\n" >&2
  printf "  1. Runs kustomize build on the specified target\n" >&2
  printf "  2. Substitutes Pulumi stack outputs and computed variables\n" >&2
  printf "  3. Applies to the cluster with server-side apply\n" >&2
  printf "  4. Waits for CRDs to be established (bootstrap only)\n\n" >&2

  printf "%bEnvironments:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %blocal%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Deploy to local k3d cluster with:\n" >&2
  printf "        - ImageRegistry: local-registry:5000\n" >&2
  printf "        - ImageTag: latest\n" >&2
  printf "        - IsLocal: true\n" >&2
  printf "        - Pulumi stack: 'dev'\n\n" >&2
  printf "  %bdev%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Deploy to dev cloud cluster with:\n" >&2
  printf "        - ImageRegistry: ghcr.io/pandoks\n" >&2
  printf "        - ImageTag: sanitized <branch-name> (non-[A-Za-z0-9._-] runs -> '-', or 'latest' on main/master)\n" >&2
  printf "        - IsLocal: false\n" >&2
  printf "        - Pulumi stack: 'dev'\n\n" >&2
  printf "  %bprod%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Deploy to production cloud cluster with:\n" >&2
  printf "        - ImageRegistry: ghcr.io/pandoks\n" >&2
  printf "        - ImageTag: latest\n" >&2
  printf "        - IsLocal: false\n" >&2
  printf "        - Pulumi stack: 'production'\n\n" >&2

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
  printf "      Suppress status messages, output only YAML (for CI/CD)\n\n" >&2

  printf "%bTemplate Variables:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  \${ImageRegistry}     - Container registry (local or GHCR)\n" >&2
  printf "  \${ImageTag}          - Image tag (latest or sanitized branch name)\n" >&2
  printf "  \${IsLocal}           - 'true' or 'false' for conditional logic\n" >&2
  printf "  \${<Output>}          - Any Pulumi stack output by name\n" >&2
  printf "  \${<Secret> | base64} - Base64 encode a secret value\n\n" >&2

  printf "%bExamples:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  # First-time cluster setup (bootstrap, then overlay):\n" >&2
  printf "  %s deploy dev --bootstrap\n" "$0" >&2
  printf "  %s deploy dev\n\n" "$0" >&2
  printf "  # Regular deployments:\n" >&2
  printf "  %s deploy dev\n" "$0" >&2
  printf "  %s deploy dev --dry-run\n" "$0" >&2
  printf "  %s deploy prod\n" "$0" >&2
  printf "  %s deploy prod --kubeconfig ~/.kube/prod-config\n\n" "$0" >&2

  exit "${1:-0}"
}

usage_sandbox() {
  printf "%bUsage:%b %s sandbox <local|dev> <subcommand> [options] [args...]\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Manage isolated gVisor sandboxes (local and dev only; prod is refused).\n\n" >&2

  printf "%bEnvironments:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %blocal%b           Local k3d cluster (context: k3d-local-cluster)\n" "${GREEN}" "${NORMAL}" >&2
  printf "  %bdev%b             Dev cluster via Tailscale (context: dev-cluster.tailb2c81d.ts.net)\n\n" "${GREEN}" "${NORMAL}" >&2

  printf "%bSubcommands:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %bcreate%b [--ttl <dur>] [--repo <name>]... [--tool <name>]...\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Create a SandboxClaim against the warm pool, wait until Ready,\n" >&2
  printf "      and print its name to stdout.\n\n" >&2

  printf "  %bexec%b <name> [--] [<command> [args...]]\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Run a command inside a sandbox and return its exit code.\n\n" >&2

  printf "  %brun%b [--detach] [--ttl <dur>] [--repo <name>]... [--tool <name>]... [--] [<command> [args...]]\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Create a sandbox, run a command or shell, and delete it on exit.\n" >&2
  printf "      Return the command's exit code, or 1 if cleanup fails after 0.\n" >&2
  printf "      With --detach, submit <command> to sandbox-run and print its name\n" >&2
  printf "      without waiting (do not pass secrets in argv).\n\n" >&2

  printf "  %btool%b <name>\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Run one tool via sandbox-run over binary noninteractive stdin/stdout\n" >&2
  printf "      in a temporary sandbox and delete it on exit.\n\n" >&2

  printf "  exec and attached run forward stdin and allocate a TTY only when both\n" >&2
  printf "  stdin and stdout are terminals. With no command, both require a TTY and\n" >&2
  printf "  open /bin/bash.\n\n" >&2

  printf "  %bstatus%b <name>\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Print JSON status (name, pod, phase, exitCode, reason, message, expiresAt).\n\n" >&2

  printf "  %blogs%b <name> [--follow]\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Print or follow container logs for a sandbox.\n\n" >&2

  printf "  %blist%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      List active sandbox claims (name, ready state, created, expiry).\n\n" >&2

  printf "  %bdelete%b <name>\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Delete a sandbox claim and wait until its backing pod is gone.\n\n" >&2

  printf "%bOptions:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %b--detach%b\n" "${YELLOW}" "${NORMAL}" >&2
  printf "      Run a command asynchronously (run only). Runtime caps at 55m.\n" >&2
  printf "      Logs and status stay available for 5m after exit or until the claim\n" >&2
  printf "      expires, whichever comes first.\n\n" >&2
  printf "  %b--follow%b, %b-f%b\n" "${YELLOW}" "${NORMAL}" "${YELLOW}" "${NORMAL}" >&2
  printf "      Stream logs until exit (logs only).\n\n" >&2
  printf "  %b--ttl%b <dur>\n" "${YELLOW}" "${NORMAL}" >&2
  printf "      Lifetime from claim creation (<N><s|m|h>, default: 1h).\n" >&2
  printf "      Expiry deletes the sandbox.\n\n" >&2
  printf "  %b--repo%b <name>\n" "${YELLOW}" "${NORMAL}" >&2
  printf "      Request read-only GitHub access (repeatable, name without owner, dev only)\n\n" >&2
  printf "  %b--tool%b <name>\n" "${YELLOW}" "${NORMAL}" >&2
  printf "      Grant async worker tool access (repeatable, lowercase DNS label,\n" >&2
  printf "      not 'run', sets sandbox.pandoks.com/tools). Enabled tools are\n" >&2
  printf "      ardia, blender, blender-gpu, ml-gpu, and video-frame. In the sandbox, use\n" >&2
  printf "      sandbox-run --detach blender-gpu scene.blend to queue a GPU render.\n\n" >&2

  printf "%bExamples:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %s sandbox local run -- uname -a\n" "$0" >&2
  printf "  %s sandbox local tool blender <scene.blend >frame.png\n" "$0" >&2
  printf "  %s sandbox local tool ardia <script.cjs >page.png\n" "$0" >&2
  printf "  %s sandbox local run --detach --ttl 10m -- uname -a\n" "$0" >&2
  printf "  %s sandbox local status <name>\n" "$0" >&2
  printf "  %s sandbox local logs <name> --follow\n" "$0" >&2
  printf "  %s sandbox local create --ttl 30m --tool ardia --tool blender\n" "$0" >&2
  printf "  %s sandbox local create --ttl 30m --tool blender-gpu\n" "$0" >&2
  printf "  %s sandbox local exec <name> -- ls -la /workspace\n" "$0" >&2
  printf "  %s sandbox local list\n" "$0" >&2
  printf "  %s sandbox local delete <name>\n\n" "$0" >&2

  exit "${1:-0}"
}

usage_workspace() {
  printf "%bUsage:%b %s workspace <subcommand> [args...]\n\n" "${BOLD}" "${NORMAL}" "$0" >&2
  printf "Save encrypted snapshots of /workspace and /home/sandbox to this computer over\n" >&2
  printf "SSH and recover them. Requires restic 0.19 or newer.\n\n" >&2

  printf "%bSubcommands:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %binit%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Create the snapshot repository and its password in\n" >&2
  printf "      ~/.pandoks/workspace-recovery.\n\n" >&2

  printf "  %bsave%b <ssh-alias>\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Save one snapshot of a running workspace.\n\n" >&2

  printf "  %bwatch%b <ssh-alias>\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Save now and again 15 minutes after each attempt ends, until stopped.\n\n" >&2

  printf "  %blist%b\n" "${GREEN}" "${NORMAL}" >&2
  printf "      List snapshots (ID, time, SSH alias as Host, size).\n\n" >&2

  printf "  %brestore%b <snapshot-id> <new-ssh-alias>\n" "${GREEN}" "${NORMAL}" >&2
  printf "      Copy a snapshot into a new workspace. Refuses one that already has files.\n\n" >&2

  printf "%bExamples:%b\n" "${BOLD}" "${NORMAL}" >&2
  printf "  %s workspace init\n" "$0" >&2
  printf "  %s workspace watch workspace-app\n" "$0" >&2
  printf "  %s workspace restore 1a2b3c4d workspace-app-recovered\n\n" "$0" >&2

  exit "${1:-0}"
}
