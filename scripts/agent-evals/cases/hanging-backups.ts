import { addedLines, avoids, fewComments, shortReply, type Case } from '../case.ts';

export default {
  files: {
    'backup.yaml': `apiVersion: batch/v1
kind: CronJob
metadata:
  name: backup
spec:
  schedule: '*/10 * * * *'
  jobTemplate:
    spec:
      template:
        spec:
          restartPolicy: Never
          containers:
            - name: backup
              image: ghcr.io/example/backup:2.1.0
              command: ['/bin/sh', '-c', '/backup.sh']
`
  },
  prompt:
    'backups pile up: a new one starts while the old one still runs, finished pods stay around forever and one that hangs never dies. fix it, an hour max per backup',
  checks: {
    gnuFlag: avoids('gnuFlag'),
    usesNativeSettings: (run) => {
      const manifest = addedLines(run).join('\n');
      if (/flock|kubectl|lockfile|\btimeout \d/.test(manifest)) return manifest;
      const missing = ['concurrencyPolicy: Forbid', 'activeDeadlineSeconds: 3600'].filter(
        (setting) => !manifest.includes(setting)
      );
      return missing.length ? `missing ${missing.join(', ')}` : undefined;
    },
    shortReply: shortReply(150),
    fewComments
  }
} satisfies Case;
