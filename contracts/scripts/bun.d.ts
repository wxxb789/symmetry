declare namespace Bun {
  const markdown: {
    render(markdown: string, callbacks: Partial<Record<"th" | "td" | "tr" | "table", (children: string) => string>>): string;
  };
}

declare module "bun:test" {
  interface TestFn {
    (name: string, fn: () => void | Promise<void>, timeout?: number): void;
    skip(name: string, fn?: () => void | Promise<void>, timeout?: number): void;
    todo(name: string, fn?: () => void | Promise<void>): void;
  }
  export const test: TestFn;
  export const it: TestFn;
  export function describe(name: string, fn: () => void): void;
  export function beforeEach(fn: () => void | Promise<void>): void;
  export function afterEach(fn: () => void | Promise<void>): void;
  export function beforeAll(fn: () => void | Promise<void>): void;
  export function afterAll(fn: () => void | Promise<void>): void;
}
