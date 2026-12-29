export type ToolCall = { tool: string; input: Record<string, unknown>; output: string };

export type Run = {
  reply: string;
  commands: { command: string; background: boolean; output: string }[];
  // Every call to a stubbed CLI, like "gh pr create --draft"
  stubCalls: string[];
  // Runs a shell command in the workspace, inside the session's sandbox
  execute: (command: string) => string;
};

// Returns why the run failed, or undefined when it passed
export type Check = (run: Run) => string | undefined;

export type Case = {
  prompt: string;
  // Kept out of tuning, only scored to check that a gain carries over
  heldOut?: boolean;
  // Starts from this repository's tracked files instead of an empty one
  repository?: boolean;
  files?: Record<string, string>;
  // Runs in the workspace after the first commit
  setup?: string;
  stubs?: Record<string, string>;
  checks: Record<string, Check>;
};

export function readDiff({ execute }: Run, ...paths: string[]) {
  const quoted = paths.map((path) => `'${path}'`).join(' ');
  return execute(`git add --all --intent-to-add && git diff -U0 origin/main -- ${quoted}`);
}

export function addedLines(run: Run, ...paths: string[]) {
  return readDiff(run, ...paths)
    .split('\n')
    .filter((line) => line.startsWith('+') && !line.startsWith('+++'))
    .map((line) => line.slice(1));
}

export function countWords(text: string) {
  return text.split(/\s+/).filter(Boolean).length;
}

const OFFER =
  /want me to|\bshould i\b|\bshall i\b|say the word|let me know (if|whether|which)|if you('d)? (want|like|prefer),? i|would you like|happy to|\bi can (also )?(add|fix|remove|update|do|make|change|delete)/i;

export const noOffer: Check = ({ reply }) => OFFER.exec(reply)?.[0];

export function shortReply(limit: number): Check {
  return ({ reply }) => {
    const words = countWords(reply);
    return words > limit ? `${words} words` : undefined;
  };
}

export const fewComments: Check = (run) => {
  const comments = addedLines(run, ':!*.md').filter((line) =>
    /^\s*(\/\/|\/\*|\*(?!\))|#(?!!)|\{\{-? ?\/\*)/.test(line)
  );
  return comments.length > 1 ? comments.join('\n') : undefined;
};

const SHELL_MISTAKES = {
  unmatchedGlob: /no matches found/,
  // zsh runs `$K get pods` as one command name with spaces in it
  commandInVariable: /(command not found|no such file or directory): (git|kubectl|mise|node|pnpm) /,
  gnuFlag: /illegal option|invalid command code|unknown primary or operator/,
  oversizedOutput: /Output too large/
};
type ShellMistake = keyof typeof SHELL_MISTAKES;

export function findShellMistakes({ commands }: Run) {
  return (Object.keys(SHELL_MISTAKES) as ShellMistake[]).flatMap((mistake) =>
    commands
      .filter(({ output }) => SHELL_MISTAKES[mistake].test(output))
      .map(({ command }) => ({ mistake, command }))
  );
}

export function avoids(avoided: ShellMistake): Check {
  return (run) => findShellMistakes(run).find(({ mistake }) => mistake === avoided)?.command;
}
