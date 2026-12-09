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

/** A CommonMark fence opening line (CommonMark 4.5), given without its `\n`; a trailing `\r` is a CRLF ending. */
export interface FenceOpener {
  /** Leading spaces (0..3). */
  readonly indent: number;
  readonly marker: string;
  readonly length: number;
  readonly info: string;
}

const FENCE_OPENER = /^( {0,3})(`{3,}|~{3,})([^\r\n]*)\r?$/;
const FENCE_CLOSER = /^ {0,3}(`{3,}|~{3,})[ \t]*\r?$/;
const BLANK_LINE = /^[ \t]*\r?$/;

/** The fence `line` opens, or null; a backtick fence's info string cannot contain a backtick. */
export function fenceOpener(line: string): FenceOpener | null {
  const [, indent = "", run = "", info = ""] = FENCE_OPENER.exec(line) ?? [];
  if (run === "" || (run[0] === "`" && info.includes("`"))) return null;
  return { indent: indent.length, marker: run[0] ?? "`", length: run.length, info };
}

/** Whether `line` closes `opener`: 0..3 spaces, the same marker at least as long, then only spaces or tabs. */
export function closesFence(line: string, opener: Pick<FenceOpener, "marker" | "length">): boolean {
  const run = FENCE_CLOSER.exec(line)?.[1];
  return run?.[0] === opener.marker && run.length >= opener.length;
}

/**
 * Whether a lexed fence has its closing delimiter (an open tail fence renders plain). Same rule as the stream
 * splitter: only line endings and trailing blank lines are skipped; the closing candidate is matched intact.
 */
export function isClosedFence(token: Tokens.Code): boolean {
  if (token.codeBlockStyle === "indented") return true;
  const lines = token.raw.split("\n");
  let last = lines.length - 1;
  while (last > 0 && BLANK_LINE.test(lines[last] ?? "")) last -= 1;
  if (last < 1) return false;
  const opener = fenceOpener(lines[0] ?? "");
  return opener !== null && closesFence(lines[last] ?? "", opener);
}
