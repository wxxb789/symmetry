import { Lexer, type Token, type Tokens } from "marked";

export const lexerOptions = { gfm: true, breaks: false } as const;

/** Approximate retained bytes per source character (UTF-16 source plus the token tree's raw/text copies). */
const CACHE_BYTES_PER_CHAR = 8;
/** Byte bound of the lexed-markdown cache (rows remount while scrolling). */
export const MARKDOWN_CACHE_BYTES = 16 * 1024 * 1024;

const tokenCache = new Map<string, { readonly tokens: Token[]; readonly bytes: number }>();
let tokenCacheBytes = 0;

/** Lexes once per distinct source within a byte-bounded LRU. */
export function lexMarkdown(source: string): Token[] {
  const hit = tokenCache.get(source);
  if (hit !== undefined) {
    tokenCache.delete(source);
    tokenCache.set(source, hit);
    return hit.tokens;
  }
  const tokens = Lexer.lex(source, lexerOptions);
  const bytes = source.length * CACHE_BYTES_PER_CHAR;
  if (bytes > MARKDOWN_CACHE_BYTES) return tokens;
  tokenCache.set(source, { tokens, bytes });
  tokenCacheBytes += bytes;
  for (const [key, entry] of tokenCache) {
    if (tokenCacheBytes <= MARKDOWN_CACHE_BYTES) break;
    tokenCache.delete(key);
    tokenCacheBytes -= entry.bytes;
  }
  return tokens;
}

export function markdownCacheStats(): { entries: number; bytes: number } {
  return { entries: tokenCache.size, bytes: tokenCacheBytes };
}

/** Lexes without caching (streaming text is lexed once per stable block or per tail flush). */
export function lexUncached(source: string): Token[] {
  return Lexer.lex(source, lexerOptions);
}

/** Whether a lexed fence has its closing delimiter (an open tail fence renders plain). */
export function isClosedFence(token: Tokens.Code): boolean {
  if (token.codeBlockStyle === "indented") return true;
  const lines = token.raw.trimEnd().split("\n");
  if (lines.length < 2) return false;
  const opener = /^ {0,3}(`{3,}|~{3,})/.exec(lines[0] ?? "")?.[1];
  const closer = lines.at(-1)?.trim() ?? "";
  return opener !== undefined && closer.startsWith(opener[0] ?? "`") && /^(`{3,}|~{3,})$/.test(closer) && closer.length >= opener.length;
}
