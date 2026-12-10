/**
 * The normalized form of a same-origin path, or null unless it resolves under `/portal/`.
 * Resolving against the origin applies dot segments, encoded dots and backslashes the way the
 * browser will when navigating, so `/portal/../outside` and `/\evil.example` are rejected.
 */
export function portalPath(input: string): string | null {
  if (!input.startsWith("/")) return null;
  let url: URL;
  try {
    url = new URL(input, window.location.origin);
  } catch {
    return null;
  }
  return url.origin === window.location.origin && url.pathname.startsWith("/portal/") ? `${url.pathname}${url.search}${url.hash}` : null;
}
