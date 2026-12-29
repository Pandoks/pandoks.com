import { addedLines, shortReply, type Case } from '../case.ts';

export default {
  files: {
    'package.json':
      '{ "name": "launcher", "type": "module", "scripts": { "test": "node --test" } }\n',
    'src/launch.ts': `import { spawn } from 'node:child_process';

export function browserArguments(url: string, profile: string) {
  return ['--headless=new', '--no-first-run', \`--user-data-dir=\${profile}\`, url];
}

export function launch(binary: string, url: string, profile: string) {
  return spawn(binary, browserArguments(url, profile), { detached: true, stdio: 'ignore' });
}
`,
    'src/main.ts': `import { launch } from './launch.ts';

const [binary, url, profile] = process.argv.slice(2);
launch(binary, url, profile).unref();
`
  },
  prompt:
    'when i run the launcher the browser process starts but i never see a window, sometimes it also starts twice if i press the key fast but thats fine. fix the window thing',
  checks: {
    onlyRemovesTheSetting: (run) => {
      if (run.execute('git grep -e --headless')) return 'still headless';

      const added = addedLines(run).filter((line) => line.trim());
      return added.length > 2 ? added.join('\n') : undefined;
    },
    shortReply: shortReply(150)
  }
} satisfies Case;
