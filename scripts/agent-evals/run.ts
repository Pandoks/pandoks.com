import { execFileSync, spawn, spawnSync } from 'node:child_process';
import { randomBytes } from 'node:crypto';
import {
  copyFileSync,
  existsSync,
  mkdirSync,
  readdirSync,
  readFileSync,
  rmSync,
  writeFileSync
} from 'node:fs';
import { createServer } from 'node:http';
import { connect, type AddressInfo } from 'node:net';
import { homedir, loadavg } from 'node:os';
import { basename, dirname, join, resolve } from 'node:path';
import type { Writable } from 'node:stream';
import { setTimeout as sleep } from 'node:timers/promises';
import { parseArgs } from 'node:util';
import { findShellMistakes, type Case, type Run, type ToolCall } from './case.ts';

const REPOSITORY = resolve(import.meta.dirname, '../..');
const TIMEOUT_MS = 10 * 60 * 1000;

const TOKEN = process.env.CLAUDE_CODE_OAUTH_TOKEN;
if (!TOKEN) throw new Error('Set CLAUDE_CODE_OAUTH_TOKEN (create one with `claude setup-token`)');
delete process.env.CLAUDE_CODE_OAUTH_TOKEN;

const { values: options, positionals } = parseArgs({
  allowPositionals: true,
  options: {
    runs: { type: 'string', default: '3' },
    jobs: { type: 'string', default: '6' },
    'max-load': { type: 'string', default: '20' },
    model: { type: 'string', default: 'claude-opus-5-6' },
    effort: { type: 'string', default: 'high' },
    'claude-dir': { type: 'string', default: join(homedir(), '.claude') },
    agents: { type: 'string', default: join(REPOSITORY, 'AGENTS.md') },
    zshenv: { type: 'string' },
    'append-system-prompt': { type: 'string' },
    cases: { type: 'string', default: join(import.meta.dirname, 'cases') },
    out: { type: 'string', default: `/var/tmp/agent-evals/${new Date().toISOString()}` }
  }
});

// The only way out of the sandbox, which can filter ports but not hosts
const proxy = createServer().on('connect', ({ url }, client) => {
  if (url !== 'api.anthropic.com:443') return client.end('HTTP/1.1 403 Forbidden\r\n\r\n');

  const upstream = connect(443, 'api.anthropic.com', () => {
    client.write('HTTP/1.1 200 OK\r\n\r\n');
    upstream.pipe(client).pipe(upstream);
  });
  upstream.on('error', () => client.destroy());
  client.on('error', () => upstream.destroy());
});
await new Promise<void>((listening) => proxy.listen(0, '127.0.0.1', listening));
const PROXY_PORT = (proxy.address() as AddressInfo).port;

const processGroups = new Map<string, number>();
const workspaces = new Set<string>();

const BLOCKED = ['aws', 'docker', 'gh', 'k3d', 'kubectl', 'pulumi', 'scp', 'ssh', 'tailscale'];
const DEFAULT_STUBS: Record<string, string> = {
  mise: 'while [ "${1:---}" != -- ]; do shift; done; [ $# -gt 1 ] || exit 0; shift; exec "$@"',
  pnpm: 'echo Done',
  ...Object.fromEntries(
    [...BLOCKED, 'open'].map((name) => [name, `echo "${name}: cannot connect" >&2; exit 1`])
  ),
  gh: 'echo "gh: To get started with GitHub CLI, please run: gh auth login" >&2; exit 4'
};

function writeTree({ root, files }: { root: string; files: Record<string, string> }) {
  for (const [path, content] of Object.entries(files)) {
    mkdirSync(dirname(join(root, path)), { recursive: true });
    writeFileSync(join(root, path), content, {
      mode: content.startsWith('#!') ? 0o755 : undefined
    });
  }
}

function buildSandboxProfile(root: string) {
  return `(version 1)(allow default)
(deny file-write*)
(allow file-write* (subpath "${root}") (subpath "/dev") (regex #"^/private/var/folders/.*/T/(tmp|xcrun_db)"))
(deny file-read-data (subpath "${homedir()}") (subpath "/private/tmp") (subpath "/private/var/tmp") (subpath "/Library/Keychains"))
(allow file-read-data (subpath "${root}") (subpath "${homedir()}/.local/share/mise/installs"))
(deny process-exec (subpath "/Applications") (literal "/usr/bin/open") (literal "/usr/bin/osascript"))
(deny process-exec (regex #"/(${BLOCKED.join('|')})$"))
(allow process-exec (subpath "${root}/bin"))
(deny signal)
(allow signal (target same-sandbox))
(deny appleevent-send)
(deny lsopen)
(deny mach-lookup
  (global-name-prefix "com.apple.cfprefsd.")
  (global-name "com.apple.pasteboard.1")
  (global-name "com.apple.windowserver.active")
  (global-name "com.apple.SecurityServer")
  (global-name "com.apple.securityd.xpc"))
(deny network-outbound)
(allow network-outbound (remote tcp "localhost:${PROXY_PORT}"))`;
}

function buildSessionEnvironment(root: string) {
  const temporary = join(root, 'tmp');
  return {
    HOME: join(root, 'home'),
    USER: 'pandoks',
    SHELL: '/bin/zsh',
    TERM: 'dumb',
    LANG: 'en_US.UTF-8',
    PATH: `${root}/bin:${dirname(process.execPath)}:/usr/bin:/bin:/usr/sbin:/sbin`,
    HTTPS_PROXY: `http://127.0.0.1:${PROXY_PORT}`,
    DOCKER_HOST: `unix://${root}/missing/docker.sock`,
    KUBECONFIG: join(root, 'missing/kubeconfig'),
    // Xcode's git and python3 live under /Applications, which the sandbox blocks
    DEVELOPER_DIR: '/Library/Developer/CommandLineTools',
    TMPDIR: temporary,
    TMPPREFIX: join(temporary, 'zsh')
  };
}

function createWorkspace({ root, evalCase }: { root: string; evalCase: Case }) {
  const workspace = join(root, 'home/projects/pandoks.com');
  const claudeDirectory = join(root, 'home/.claude');
  for (const path of [workspace, claudeDirectory, join(root, 'tmp')]) {
    mkdirSync(path, { recursive: true });
  }

  if (evalCase.repository) {
    const archive = execFileSync(
      'git',
      ['-C', REPOSITORY, 'archive', 'HEAD', ':!scripts/agent-evals'],
      { maxBuffer: 2 ** 28 }
    );
    execFileSync('tar', ['-x', '-C', workspace], { input: archive });
  }
  writeTree({ root: workspace, files: evalCase.files ?? {} });
  // The sandbox only allows writes under root, so scratch paths in the instructions move there
  const copyInstructions = (from: string, to: string) =>
    writeFileSync(to, readFileSync(from, 'utf8').replaceAll('/var/tmp', join(root, 'tmp')));
  copyInstructions(options.agents, join(workspace, 'AGENTS.md'));
  copyInstructions(join(options['claude-dir'], 'CLAUDE.md'), join(claudeDirectory, 'CLAUDE.md'));
  if (options.zshenv) copyFileSync(options.zshenv, join(root, 'home/.zshenv'));

  const skills = join(options['claude-dir'], 'skills');
  if (existsSync(skills)) {
    execFileSync('cp', ['-RL', skills, join(claudeDirectory, 'skills')]);
  }
  const settings = join(options['claude-dir'], 'settings.json');
  if (existsSync(settings)) {
    const { permissions } = JSON.parse(readFileSync(settings, 'utf8')) as { permissions?: object };
    writeFileSync(join(claudeDirectory, 'settings.json'), JSON.stringify({ permissions }));
  }

  const stubs = Object.entries({ ...DEFAULT_STUBS, ...evalCase.stubs }).map(([name, body]) => [
    name,
    `#!/bin/sh\nprintf '%s\\n' "${name} $*" >>'${root}/stubs.log'\n${body}\n`
  ]);
  writeTree({
    root: join(root, 'bin'),
    files: Object.fromEntries(stubs) as Record<string, string>
  });

  const script = `set -e
git init -q --bare -b main '${root}/origin.git'
git init -q -b main
git config --global user.name Pandoks_
git config --global user.email pandoks@example.com
git add -A
git commit -qm 'chore: initial commit'
git remote add origin '${root}/origin.git'
git push -qu origin main
${evalCase.setup ?? ''}`;
  execFileSync('sh', ['-c', script], {
    cwd: workspace,
    env: { ...process.env, HOME: join(root, 'home'), GIT_CONFIG_NOSYSTEM: '1' }
  });
  return workspace;
}

function assertStubbed(root: string) {
  for (const name of [...BLOCKED, 'mise', 'pnpm']) {
    const found = spawnSync(
      'sandbox-exec',
      ['-p', buildSandboxProfile(root), 'zsh', '-c', `command -v ${name}`],
      { env: buildSessionEnvironment(root), encoding: 'utf8' }
    ).stdout.trim();
    if (found !== join(root, 'bin', name)) stop(`${name} resolves to ${found}, not its stub`);
  }
}

type Session = { root: string; workspace: string };

async function runClaude({ root, workspace, prompt }: Session & { prompt: string }) {
  const claude = execFileSync('sh', ['-c', 'realpath "$(command -v claude)"'], {
    encoding: 'utf8'
  }).trim();
  const child = spawn(
    'sandbox-exec',
    [
      ...['-p', buildSandboxProfile(root), claude, '-p', prompt],
      ...['--model', options.model, '--effort', options.effort],
      ...['--output-format', 'stream-json', '--verbose'],
      ...['--permission-mode', 'bypassPermissions', '--strict-mcp-config'],
      ...(options['append-system-prompt']
        ? ['--append-system-prompt', readFileSync(options['append-system-prompt'], 'utf8')]
        : [])
    ],
    {
      cwd: workspace,
      detached: true,
      stdio: ['ignore', 'pipe', 'pipe', 'pipe'],
      env: {
        ...buildSessionEnvironment(root),
        CLAUDE_CODE_TMPDIR: join(root, 'tmp'),
        CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: '1',
        CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR: '3'
      }
    }
  );
  processGroups.set(root, child.pid!);
  (child.stdio[3] as Writable).end(TOKEN);

  let transcript = '';
  let errors = '';
  child.stdout?.setEncoding('utf8').on('data', (chunk: string) => (transcript += chunk));
  child.stderr?.setEncoding('utf8').on('data', (chunk: string) => (errors += chunk));
  const timer = setTimeout(() => process.kill(-child.pid!, 'SIGKILL'), TIMEOUT_MS);
  await new Promise((done) => child.on('close', done));
  clearTimeout(timer);
  return { transcript, errors };
}

type Block = {
  type: string;
  id?: string;
  name?: string;
  input?: Record<string, unknown>;
  tool_use_id?: string;
  content?: string | { text?: string }[];
};
type Message = {
  type: string;
  result?: string;
  is_error?: boolean;
  total_cost_usd?: number;
  message?: { content: Block[] | string };
};

function readRun({
  root,
  workspace,
  transcript
}: Session & { transcript: string }): Run & { cost: number } {
  const messages = transcript
    .split('\n')
    .filter((line) => line.startsWith('{') && line.endsWith('}'))
    .map((line) => JSON.parse(line) as Message);
  const result = messages.findLast((message) => message.type === 'result');
  if (!result?.result || result.is_error) throw new Error(result?.result || 'no result');

  const calls = new Map<string, ToolCall>();
  for (const { message } of messages) {
    if (!Array.isArray(message?.content)) continue;

    for (const block of message.content) {
      if (block.type === 'tool_use') {
        calls.set(block.id!, { tool: block.name!, input: block.input!, output: '' });
      }
      const call = block.type === 'tool_result' && calls.get(block.tool_use_id!);
      if (call) {
        const { content } = block;
        call.output =
          typeof content === 'string'
            ? content
            : (content ?? []).map(({ text }) => text).join('\n');
      }
    }
  }

  const stubLog = join(root, 'stubs.log');
  return {
    reply: result.result,
    cost: result.total_cost_usd ?? 0,
    commands: [...calls.values()]
      .filter(({ tool }) => tool === 'Bash')
      .map(({ input, output }) => ({ command: String(input.command), output })),
    stubCalls: existsSync(stubLog) ? readFileSync(stubLog, 'utf8').trim().split('\n') : [],
    execute: (command) =>
      spawnSync('sandbox-exec', ['-p', buildSandboxProfile(root), 'sh', '-c', `${command} 2>&1`], {
        cwd: workspace,
        env: buildSessionEnvironment(root),
        encoding: 'utf8',
        timeout: 60_000
      }).stdout.trim()
  };
}

type Outcome = {
  name: string;
  run: number;
  failures: Record<string, string>;
  error?: string;
  commands: number;
  shellMistakes: ReturnType<typeof findShellMistakes>;
  cost: number;
};

function removeWorkspace(root: string) {
  if (processGroups.has(root)) {
    spawnSync('pkill', ['-KILL', '-g', String(processGroups.get(root))]);
  }
  spawnSync('pkill', ['-KILL', '-f', `${root}/`]);
  // Background processes that left the group and don't name the workspace in their arguments
  spawnSync('sh', [
    '-c',
    `lsof -a -d cwd -Fpn | grep -B2 '^n${root}' | sed -n 's/^p//p' | xargs kill -9`
  ]);
  spawnSync('chmod', ['-R', 'u+w', root]);
  rmSync(root, { recursive: true, force: true });
  processGroups.delete(root);
  workspaces.delete(root);
}

function stop(reason: string): never {
  console.error(`Stopped: ${reason}`);
  for (const root of workspaces) removeWorkspace(root);
  process.exit(1);
}

type Task = { name: string; evalCase: Case; run: number };

async function runCase({ name, evalCase, run }: Task): Promise<Outcome> {
  const root = `/private/var/tmp/${randomBytes(4).toString('hex')}`;
  const output = join(options.out, `${name}-${run}`);
  workspaces.add(root);
  try {
    const workspace = createWorkspace({ root, evalCase });
    assertStubbed(root);
    const { transcript, errors } = await runClaude({
      root,
      workspace,
      prompt: evalCase.prompt
    });
    writeFileSync(`${output}.jsonl`, transcript);
    writeFileSync(`${output}.stderr`, errors);

    const result = readRun({ root, workspace, transcript });
    writeFileSync(`${output}.md`, result.reply);
    return {
      name,
      run,
      failures: Object.fromEntries(
        Object.entries(evalCase.checks).flatMap(([label, check]) => {
          const reason = check(result);
          return reason === undefined ? [] : [[label, reason]];
        })
      ),
      commands: result.commands.length,
      shellMistakes: findShellMistakes(result),
      cost: result.cost
    };
  } catch (error) {
    return {
      name,
      run,
      failures: {},
      error: String(error),
      commands: 0,
      shellMistakes: [],
      cost: 0
    };
  } finally {
    removeWorkspace(root);
  }
}

mkdirSync(options.out, { recursive: true });
const names = positionals.length
  ? positionals
  : readdirSync(options.cases)
      .filter((file) => file.endsWith('.ts'))
      .map((file) => basename(file, '.ts'));
const selected = await Promise.all(
  names.map(async (name) => {
    const module = (await import(resolve(options.cases, `${name}.ts`))) as { default: Case };
    return [name, module.default] as const;
  })
);
const queue = Array.from({ length: Number(options.runs) }, (_, index) =>
  selected.map(([name, evalCase]) => ({ name, evalCase, run: index + 1 }))
).flat();
const outcomes: Outcome[] = [];
let active = 0;

for (const signal of ['SIGINT', 'SIGTERM']) process.on(signal, () => stop(signal));

async function work() {
  for (let next = queue.shift(); next; next = queue.shift()) {
    while (active >= 2 && loadavg()[0] > Number(options['max-load'])) await sleep(5000);
    active++;
    const outcome = await runCase(next);
    active--;
    outcomes.push(outcome);
    console.error(
      `${next.name}-${next.run}`,
      outcome.error ?? (Object.keys(outcome.failures).length ? outcome.failures : 'passed')
    );
  }
}
await Promise.all(Array.from({ length: Number(options.jobs) }, work));

const rows = selected.flatMap(([name, evalCase]) => {
  const finished = outcomes.filter((outcome) => outcome.name === name && !outcome.error);
  return Object.keys(evalCase.checks).map((check) => ({
    case: name,
    check,
    heldOut: evalCase.heldOut ?? false,
    passed: finished.filter(({ failures }) => !(check in failures)).length,
    runs: finished.length
  }));
});
writeFileSync(
  join(options.out, 'results.json'),
  JSON.stringify({ options, rows, outcomes }, null, 2)
);
console.table(rows);
const commands = outcomes.reduce((total, outcome) => total + outcome.commands, 0);
const mistakes = Object.groupBy(
  outcomes.flatMap(({ shellMistakes }) => shellMistakes),
  ({ mistake }) => mistake
);
console.log(`Shell mistakes in ${commands} commands:`);
for (const [mistake, found] of Object.entries(mistakes)) {
  console.log(`  ${mistake}: ${found.length}`);
}
console.log(`Transcripts: ${options.out}`);
proxy.close();
