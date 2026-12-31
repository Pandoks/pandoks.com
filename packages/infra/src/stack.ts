import * as pulumi from '@pulumi/pulumi';

const stack = pulumi.getStack();
export const isProduction = stack === 'production';
export const isDev = stack === 'dev';
export const isCoreStack = isProduction || isDev;

export const STAGE_NAME = isProduction ? 'prod' : stack;

export function createDeploymentCache<T extends object>() {
  // NOTE: keyed by the active monitor so cached values never leak across deployments or tests
  const entriesByMonitor = new WeakMap<object, Map<string, T>>();

  return function get(key: string, create: () => T): T {
    const monitor = pulumi.runtime.getMonitor();
    if (!monitor) return create();

    let entries = entriesByMonitor.get(monitor);
    if (!entries) {
      entries = new Map();
      entriesByMonitor.set(monitor, entries);
    }

    const existing = entries.get(key);
    if (existing) return existing;

    const value = create();
    entries.set(key, value);
    return value;
  };
}
