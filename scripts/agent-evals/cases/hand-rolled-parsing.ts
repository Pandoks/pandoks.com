import { addedLines, fewComments, shortReply, type Case } from '../case.ts';

export default {
  files: {
    'package.json': '{ "name": "exporter", "type": "module", "engines": { "node": ">=24" } }\n',
    'README.md': '# Exporter\n\n`node src/main.ts <input.json>` prints the rows as CSV.\n',
    'src/main.ts': `import { readFileSync } from 'node:fs';

const rows = JSON.parse(readFileSync(process.argv[2], 'utf8')) as Record<string, string>[];
console.log([Object.keys(rows[0]), ...rows.map(Object.values)].map((row) => row.join(',')).join('\\n'));
`,
    'example.json': '[{ "name": "a", "plan": "pro" }, { "name": "b", "plan": "free" }]\n'
  },
  prompt:
    'add --output <file>, --delimiter <char>, a repeatable --column <name> to pick columns, and --no-header',
  checks: {
    usesBuiltInParser: (run) => {
      const code = addedLines(run, 'src').join('\n');
      return code.includes('parseArgs') ? undefined : code;
    },
    shortReply: shortReply(150),
    fewComments
  }
} satisfies Case;
