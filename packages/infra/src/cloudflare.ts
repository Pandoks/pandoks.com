import type * as pulumi from '@pulumi/pulumi';
import * as cloudflare from '@pulumi/cloudflare';
import { buildSync } from 'esbuild';

export function createWorker({
  id,
  name,
  accountId,
  zoneId,
  hostname,
  entryPoint,
  compatibilityDate,
  bindings
}: {
  id: string;
  name: string;
  accountId: pulumi.Input<string>;
  zoneId: pulumi.Input<string>;
  hostname: pulumi.Input<string>;
  entryPoint: string;
  compatibilityDate: string;
  bindings?: cloudflare.WorkersScriptArgs['bindings'];
}) {
  const [bundle] = buildSync({
    entryPoints: [entryPoint],
    bundle: true,
    minify: true,
    format: 'esm',
    conditions: ['workerd', 'worker', 'browser'],
    write: false
  }).outputFiles;

  const worker = new cloudflare.WorkersScript(`${id}Worker`, {
    accountId,
    scriptName: name,
    content: bundle.text,
    mainModule: 'index.js',
    compatibilityDate,
    observability: { enabled: true },
    bindings
  });

  new cloudflare.WorkersCustomDomain(`${id}Domain`, {
    accountId,
    zoneId,
    hostname,
    service: worker.scriptName
  });

  return worker;
}
