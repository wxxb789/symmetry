declare namespace Bun {
  interface FileBlob {
    readonly size: number;
    slice(start?: number, end?: number): Blob;
    text(): Promise<string>;
  }

  interface Subprocess {
    readonly pid: number;
    readonly exitCode: number | null;
    readonly signalCode: NodeJS.Signals | null;
    readonly exited: Promise<number>;
    kill(signal?: number | NodeJS.Signals): void;
  }

  interface SyncSubprocess {
    readonly exitCode: number;
    readonly stdout: Buffer;
    readonly stderr: Buffer;
  }

  type SpawnStdio = "ignore" | "inherit" | "pipe" | FileBlob;

  interface SpawnOptions {
    cwd?: string;
    env?: NodeJS.ProcessEnv;
    stdin?: SpawnStdio;
    stdout?: SpawnStdio;
    stderr?: SpawnStdio;
    windowsHide?: boolean;
    windowsVerbatimArguments?: boolean;
    detached?: boolean;
  }

  function file(path: string): FileBlob;
  function spawn(cmd: readonly string[], options?: SpawnOptions): Subprocess;
  function spawnSync(cmd: readonly string[], options?: SpawnOptions): SyncSubprocess;
  function which(bin: string, options?: { PATH?: string; cwd?: string }): string | null;
  function sleep(ms: number): Promise<void>;
  function serve(options: {
    port?: number;
    fetch(req: Request): Response | Promise<Response>;
  }): {
    readonly port: number;
    stop(closeActiveConnections?: boolean): Promise<void>;
  };

  class CryptoHasher {
    constructor(algorithm: string);
    update(data: Uint8Array | string): this;
    digest(encoding: "hex" | "base64"): string;
  }

  const markdown: {
    render(markdown: string, callbacks: Partial<Record<"th" | "td" | "tr" | "table", (children: string) => string>>): string;
  };

  const YAML: {
    parse(source: string): unknown;
  };
}

declare module "bun:test" {
  interface TestFn {
    (name: string, fn: () => void | Promise<void>, timeout?: number): void;
    skip(name: string, fn?: () => void | Promise<void>, timeout?: number): void;
    skipIf(condition: boolean): (name: string, fn: () => void | Promise<void>, timeout?: number) => void;
    todo(name: string, fn?: () => void | Promise<void>): void;
  }
  export const test: TestFn;
  export const it: TestFn;
  export function describe(name: string, fn: () => void): void;
  export function afterEach(fn: () => void | Promise<void>): void;
  export function afterAll(fn: () => void | Promise<void>): void;
  export function beforeEach(fn: () => void | Promise<void>): void;
  export function beforeAll(fn: () => void | Promise<void>): void;
}
