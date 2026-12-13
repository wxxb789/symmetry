export const shellQuote = (value: string): string => (/^[A-Za-z0-9_./:\\-]+$/.test(value) ? value : `"${value.replaceAll('"', '\\"')}"`);

/** A child env that drops the given keys; an installed toolchain may export a stale `GOROOT`. */
export const envWithout = (keys: readonly string[], overlay: NodeJS.ProcessEnv = {}): NodeJS.ProcessEnv => {
  const env: NodeJS.ProcessEnv = {};
  for (const [name, value] of Object.entries(process.env)) {
    if (!keys.includes(name)) env[name] = value;
  }
  return { ...env, ...overlay };
};
