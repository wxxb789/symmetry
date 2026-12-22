declare module "bun:sqlite" {
  export class Database {
    constructor(filename?: string, options?: { readonly?: boolean; create?: boolean; readwrite?: boolean });
    exec(sql: string): void;
    run(sql: string, params?: readonly unknown[]): void;
    query(sql: string): { get(...params: readonly unknown[]): unknown; all(...params: readonly unknown[]): unknown[] };
    close(): void;
  }
}
