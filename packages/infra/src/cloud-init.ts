export function renderCloudInit({
  config,
  environment
}: {
  config: string;
  environment: Readonly<Record<string, string | undefined>>;
}): string {
  return config.replace(/\$\{([A-Z0-9_]+)\}/g, (_, name: string) => {
    const value = environment[name];
    if (value === undefined) throw new Error(`Missing cloud-init variable ${name}`);
    return value;
  });
}
