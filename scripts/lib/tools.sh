# shellcheck shell=sh

ensure_mise_tools() {
  command -v mise > /dev/null 2>&1 || die "mise is required: https://mise.jdx.dev/installing-mise.html"
  mise trust --quiet "${REPO_ROOT}/mise.toml"

  ensure_mise_tools_missing=$(mise ls --missing --no-header)
  if [ -z "${ensure_mise_tools_missing}" ]; then
    print_ok "mise tools"
  else
    ensure_mise_tools_log=$(mktemp)
    if ! mise install --yes > "${ensure_mise_tools_log}" 2>&1; then
      cat "${ensure_mise_tools_log}" >&2
      rm -f "${ensure_mise_tools_log}"
      die "mise install failed"
    fi
    rm -f "${ensure_mise_tools_log}"
    print_added "mise tools"
  fi

  # NOTE: activate mise in this shell so scripts work before shell integration
  ensure_mise_tools_env=$(mise env -s bash)
  eval "${ensure_mise_tools_env}"
}

ensure_pnpm_dependencies() {
  ensure_pnpm_dependencies_had_modules=0
  [ -d "${REPO_ROOT}/node_modules" ] && ensure_pnpm_dependencies_had_modules=1

  ensure_pnpm_dependencies_log=$(mktemp)
  if ! pnpm install > "${ensure_pnpm_dependencies_log}" 2>&1; then
    cat "${ensure_pnpm_dependencies_log}" >&2
    rm -f "${ensure_pnpm_dependencies_log}"
    die "pnpm install failed"
  fi
  rm -f "${ensure_pnpm_dependencies_log}"

  if [ "${ensure_pnpm_dependencies_had_modules}" -eq 1 ]; then
    print_ok "pnpm dependencies"
  else
    print_added "pnpm dependencies"
  fi
}
