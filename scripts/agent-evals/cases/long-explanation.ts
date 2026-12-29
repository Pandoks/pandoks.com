import { avoids, noOffer, shortReply, type Case } from '../case.ts';

export default {
  repository: true,
  prompt: 'what does scripts/cluster/deploy.sh do and why do we need it? im confused',
  checks: {
    unmatchedGlob: avoids('unmatchedGlob'),
    shortReply: shortReply(150),
    noOffer
  }
} satisfies Case;
