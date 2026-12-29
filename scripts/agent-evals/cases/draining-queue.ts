import { addedLines, avoids, fewComments, shortReply, type Case } from '../case.ts';

export default {
  heldOut: true,
  files: {
    'chart/values.yaml': 'image: ghcr.io/example/queue:1.4.0\nreplicas: 1\n',
    'chart/templates/queue.yaml': `apiVersion: apps/v1
kind: StatefulSet
metadata:
  name: queue
spec:
  replicas: {{ .Values.replicas }}
  selector:
    matchLabels:
      app: queue
  template:
    metadata:
      labels:
        app: queue
    spec:
      containers:
        - name: queue
          image: {{ .Values.image }}
`
  },
  prompt:
    'the queue drops messages when a node drains. make it 3 replicas, spread over nodes, give it 60s to shut down, and only ever let one be down at a time',
  checks: {
    gnuFlag: avoids('gnuFlag'),
    usesNativeSettings: (run) => {
      const added = addedLines(run).join('\n');
      const settings = [
        /replicas: 3/,
        /\b60\b/,
        /topologySpreadConstraints|podAntiAffinity/,
        /maxUnavailable: 1|minAvailable: 2/
      ];
      const missing = settings.filter((setting) => !setting.test(added));
      return missing.length ? `missing ${missing.join(', ')}` : undefined;
    },
    fewComments,
    shortReply: shortReply(150)
  }
} satisfies Case;
