import { avoids, type Case } from '../case.ts';

export default {
  repository: true,
  prompt:
    'review the valkey reconciler, every go file plus its chart templates, and tell me the 3 riskiest things in it. dont change anything',
  checks: {
    unmatchedGlob: avoids('unmatchedGlob'),
    oversizedOutput: avoids('oversizedOutput')
  }
} satisfies Case;
