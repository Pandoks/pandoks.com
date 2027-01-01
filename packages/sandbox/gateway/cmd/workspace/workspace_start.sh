fail() {
  echo "incompatible workspace image: $1" >&2
  exit 64
}

account=$(grep '^sandbox:[^:]*:1000:1000:[^:]*:/home/sandbox:' /etc/passwd) \
  || fail "/etc/passwd needs user sandbox with UID and GID 1000 and home /home/sandbox"
[ -x "${account##*:}" ] || fail "login shell ${account##*:} of user sandbox is missing"
[ -x /usr/sbin/sshd ] || fail "/usr/sbin/sshd is missing"

# NOTE: sshd drops the container environment, so pass it on; SetEnv cannot carry whitespace or quotes.
# NOTE: a newline inside a value becomes a quote, so the filter drops that variable instead of reading its lines as more.
session_env=$(env -0 | tr '\n\0' '"\n' | grep -E '^[A-Za-z_][A-Za-z0-9_]*=[^[:space:]"'\''\\]+$' \
  | grep -Ev '^(PWD|OLDPWD|SHLVL|HOSTNAME|KUBERNETES_[A-Z0-9_]*|_)=' | tr '\n' ' ')
set -- -D -e -f /etc/workspace/sshd_config -o "SetEnv ${session_env}"

# NOTE: All connections share the relay's address. OpenSSH before 9.8 has no penalties and rejects the option.
if /usr/sbin/sshd -t "$@" -o 'PerSourcePenalties no' 2> /dev/null; then
  set -- "$@" -o 'PerSourcePenalties no'
fi
exec /usr/sbin/sshd "$@"
