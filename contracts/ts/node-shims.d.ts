declare module "node:fs" {
  export interface Dirent {
    name: string;
    isDirectory(): boolean;
  }

  interface FileSystem {
    existsSync(path: string): boolean;
    readdirSync(path: string): string[];
    readdirSync(path: string, options: { withFileTypes: true }): Dirent[];
    readFileSync(path: string): Uint8Array;
    readFileSync(path: string, encoding: "utf8"): string;
  }

  const fs: FileSystem;
  export default fs;
}

declare module "node:path" {
  interface Path {
    basename(value: string, suffix?: string): string;
    dirname(value: string): string;
    join(...segments: string[]): string;
    resolve(...segments: string[]): string;
  }

  const path: Path;
  export default path;
}
