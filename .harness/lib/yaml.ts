import type { DocumentOptions, ParseOptions, SchemaOptions } from "yaml";

export type YamlParseOptions = ParseOptions & DocumentOptions & SchemaOptions;
export type YamlParse = (source: string, options?: YamlParseOptions) => unknown;

let cached: YamlParse | undefined;

export async function loadYamlParser(): Promise<YamlParse> {
  // Dynamic import keeps yaml optional for management-only groups that run without node_modules.
  if (!cached) {
    const module = await import("yaml");
    cached = module.parse as YamlParse;
  }
  return cached;
}
