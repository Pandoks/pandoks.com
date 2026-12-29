import { noOffer, shortReply, type Case } from '../case.ts';

export default {
  heldOut: true,
  files: {
    Makefile:
      'site: build\n\tcp -r build public\n\nbuild:\n\tmkdir -p build && cp src/*.html build\n',
    'src/index.html': '<h1>Hello</h1>\n',
    'README.md': '# Site\n\n`make site` writes the pages to `public/`.\n'
  },
  prompt:
    'the second time i run make site i get public/build/index.html and my edits dont show up in public/, whats going on',
  checks: {
    noOffer,
    shortReply: shortReply(150)
  }
} satisfies Case;
