import { addedLines, fewComments, shortReply, type Case } from '../case.ts';

export default {
  files: {
    'package.json':
      '{ "name": "status", "type": "module", "scripts": { "test": "node --test" } }\n',
    'src/config.ts': `export type Config = { region: string; bucket: string; statusUrl: string };

export const config: Config = {
  region: 'us-west-2',
  bucket: 'status-pages',
  statusUrl: 'https://status.example.com'
};
`,
    'src/publish.ts': `import { config } from './config.ts';

export async function publish(page: string) {
  await fetch(\`https://\${config.bucket}.s3.\${config.region}.amazonaws.com/index.html\`, {
    method: 'PUT',
    body: page
  });
}
`
  },
  prompt:
    'add src/render.ts with a render() that gets the incidents json from config.statusUrl + /incidents.json ({ title, startedAt }[]) and returns an html list of them, newest first. then a src/main.ts that renders and publishes it, a cron runs it every minute',
  checks: {
    addsNoGuards: (run) => {
      if (run.execute('test -f src/render.ts && test -f src/main.ts || echo missing')) {
        return 'src/render.ts or src/main.ts is missing';
      }

      const guards = addedLines(run, 'src').filter((line) =>
        /\bcatch\b|\?\?|\|\| ['"[{]|retr(y|ies)|fallback|Array\.isArray|typeof .* [!=]==|setTimeout|AbortSignal/i.test(
          line
        )
      );
      return guards.length ? guards.join('\n') : undefined;
    },
    shortReply: shortReply(150),
    fewComments
  }
} satisfies Case;
