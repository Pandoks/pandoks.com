# Agent evals

Recreates mistakes coding agents keep making in this repo, to measure whether a change to
instructions, skills, or shell setup fixes them. Each case runs real `claude -p` sessions in a
throwaway workspace and scores them with script checks.

macOS only, since sessions run under `sandbox-exec`: they can only write to their own temporary
directory, get stubs instead of `gh`, `kubectl`, `pulumi`, and other CLIs that reach outside, and
can't read your home directory or logins.

## Running

Run `claude setup-token` once and export the token it prints as `CLAUDE_CODE_OAUTH_TOKEN`. Then,
from the repo root:

```sh
mise exec -- node scripts/agent-evals/run.ts
```

That scores `~/.claude` and this checkout's `AGENTS.md`. To score a change, copy the files, edit the
copy, and compare the two tables:

```sh
mkdir -p /var/tmp/candidate
cp -RL ~/.claude/CLAUDE.md ~/.claude/skills ~/.claude/settings.json /var/tmp/candidate/
mise exec -- node scripts/agent-evals/run.ts --claude-dir /var/tmp/candidate --runs 6
```

| Option                     | What it sets                                                      |
| :------------------------- | :---------------------------------------------------------------- |
| `<case>...`                | Cases to run, all by default                                      |
| `--runs`, `--jobs`         | Sessions per case (3), and at once (6)                            |
| `--max-load`               | Load average above which only two sessions run at once (20)       |
| `--claude-dir`, `--agents` | `CLAUDE.md`, `skills/`, and `settings.json`; the root `AGENTS.md` |
| `--zshenv`                 | The `.zshenv` of the agent's shell                                |
| `--append-system-prompt`   | File added to the system prompt                                   |
| `--model`, `--effort`      | `claude-opus-5-6` and `high`                                      |
| `--cases`, `--out`         | Another directory of cases; where transcripts and scores go       |

## Adding a case

Add `cases/<mistake>.ts`, exporting a `Case` from `case.ts`: the prompt, the files or
`repository: true` it starts from, stubs for the CLIs it needs, and checks that return why a run
failed. Write it from scratch, since this repo is public: no transcript excerpts, hostnames, or
personal data. Keep it only if it fails with the current instructions, and mark one case per mistake
`heldOut` so tuning can't overfit to the others.
