let cached;

export async function loadYamlParser() {
  if (!cached) {
    const module = await import("yaml");
    cached = module.parse;
  }
  return cached;
}
