// Untrusted-content boundary for prose (frontend-solid2-ui-dx.md §1.1).
//
// `marked.lexer()` tokens render through Solid components as text nodes; nothing
// here assigns innerHTML. Raw HTML blocks and inline HTML render as inert text.
// Links survive only for https:, http:, mailto: and same-origin /portal/ paths,
// with rel="noopener noreferrer"; images never load (no beacon), they render as
// their alt text. Code fences render through the Shiki worker's token arrays.
import DOMPurify from "dompurify";
import { Lexer, marked, type Token, type Tokens } from "marked";
import type { JSX } from "@solidjs/web";
import { createEffect, createMemo, createSignal, For, Show } from "solid-js";
import { requestHighlight, type HighlightResult } from "./highlighter.ts";

const lexerOptions = { gfm: true, breaks: false } as const;

/** Returns the href to render, or null when the link must stay plain text. */
export function safeHref(href: string): string | null {
  const trimmed = href.trim();
  if (trimmed.startsWith("/portal/") && !trimmed.startsWith("//")) return trimmed;
  let url: URL;
  try {
    url = new URL(trimmed);
  } catch {
    return null;
  }
  return url.protocol === "https:" || url.protocol === "http:" || url.protocol === "mailto:" ? url.href : null;
}

const tokenCache = new Map<string, Token[]>();
const TOKEN_CACHE_ENTRIES = 1024;

/** Lexes once per distinct source (rows remount while scrolling). */
export function lexMarkdown(source: string): Token[] {
  const hit = tokenCache.get(source);
  if (hit !== undefined) return hit;
  const tokens = Lexer.lex(source, lexerOptions);
  tokenCache.set(source, tokens);
  if (tokenCache.size > TOKEN_CACHE_ENTRIES) {
    const oldest = tokenCache.keys().next();
    if (!oldest.done) tokenCache.delete(oldest.value);
  }
  return tokens;
}

/** Lexes without caching (a streaming tail changes every frame). */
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

let purifier: ReturnType<typeof DOMPurify> | null = null;

/** HTML for copy/export only, sanitized once by DOMPurify; never inserted into the page. */
export function exportSanitizedHtml(source: string): string {
  if (purifier === null) {
    purifier = DOMPurify(window);
    // The same link allowlist as the renderer; DOMPurify alone keeps protocol-relative hrefs.
    purifier.addHook("afterSanitizeAttributes", (node) => {
      const href = node.getAttribute("href");
      if (href !== null && safeHref(href) === null) node.removeAttribute("href");
    });
  }
  const html = marked.parse(source, { ...lexerOptions, async: false });
  return purifier.sanitize(html, { FORBID_TAGS: ["style", "form", "input", "svg", "math", "img", "iframe"] });
}

export function Markdown(props: { readonly source: string; readonly blockKey: string }): JSX.Element {
  const tokens = createMemo(() => lexMarkdown(props.source));
  return <Blocks tokens={tokens()} blockKey={props.blockKey} />;
}

export function Blocks(props: { readonly tokens: readonly Token[]; readonly blockKey: string }): JSX.Element {
  return <For each={props.tokens}>{(token, index) => <Block token={token} blockKey={`${props.blockKey}:${String(index())}`} />}</For>;
}

function Block(props: { readonly token: Token; readonly blockKey: string }): JSX.Element {
  return <>{renderBlock(props.token, props.blockKey)}</>;
}

/** One block token as JSX. Tokens are immutable, so this runs once per mounted token. */
function renderBlock(t: Token, blockKey: string): JSX.Element {
  switch (t.type) {
    case "space":
      return null;
    case "paragraph":
      return (
        <p class="md-p">
          <Inline tokens={(t as Tokens.Paragraph).tokens} />
        </p>
      );
    case "heading": {
      const heading = t as Tokens.Heading;
      return (
        <p class="md-heading" role="heading" aria-level={Math.min(6, heading.depth + 2)}>
          <Inline tokens={heading.tokens} />
        </p>
      );
    }
    case "code": {
      const code = t as Tokens.Code;
      return <CodeBlock code={code.text} lang={code.lang ?? ""} closed={isClosedFence(code)} blockId={blockKey} />;
    }
    case "blockquote":
      return (
        <blockquote class="md-quote">
          <Blocks tokens={(t as Tokens.Blockquote).tokens} blockKey={blockKey} />
        </blockquote>
      );
    case "list": {
      const list = t as Tokens.List;
      const items = (
        <For each={list.items}>
          {(item, i) => (
            <li>
              <Blocks tokens={item.tokens} blockKey={`${blockKey}.${String(i())}`} />
            </li>
          )}
        </For>
      );
      return list.ordered ? <ol class="md-list md-ol">{items}</ol> : <ul class="md-list md-ul">{items}</ul>;
    }
    case "hr":
      return <hr class="md-hr" />;
    case "table": {
      const table = t as Tokens.Table;
      return (
        <div class="md-table-wrap">
          <table class="md-table">
            <thead>
              <tr>
                <For each={table.header}>
                  {(cell) => (
                    <th>
                      <Inline tokens={cell.tokens} />
                    </th>
                  )}
                </For>
              </tr>
            </thead>
            <tbody>
              <For each={table.rows}>
                {(row) => (
                  <tr>
                    <For each={row}>
                      {(cell) => (
                        <td>
                          <Inline tokens={cell.tokens} />
                        </td>
                      )}
                    </For>
                  </tr>
                )}
              </For>
            </tbody>
          </table>
        </div>
      );
    }
    case "text": {
      const text = t as Tokens.Text;
      return <p class="md-p">{text.tokens === undefined ? text.text : <Inline tokens={text.tokens} />}</p>;
    }
    default:
      // `html` and any unknown block: inert text, exactly as written.
      return <p class="md-p md-raw">{"raw" in t ? t.raw : ""}</p>;
  }
}

function Inline(props: { readonly tokens: readonly Token[] | undefined }): JSX.Element {
  return <For each={props.tokens ?? []}>{(token) => <InlineToken token={token} />}</For>;
}

function InlineToken(props: { readonly token: Token }): JSX.Element {
  return <>{renderInline(props.token)}</>;
}

function renderInline(t: Token): JSX.Element {
  switch (t.type) {
    case "strong":
      return (
        <strong class="font-semibold">
          <Inline tokens={(t as Tokens.Strong).tokens} />
        </strong>
      );
    case "em":
      return (
        <em>
          <Inline tokens={(t as Tokens.Em).tokens} />
        </em>
      );
    case "del":
      return (
        <del>
          <Inline tokens={(t as Tokens.Del).tokens} />
        </del>
      );
    case "codespan":
      return <code class="md-code">{(t as Tokens.Codespan).text}</code>;
    case "br":
      return <br />;
    case "link": {
      const link = t as Tokens.Link;
      const href = safeHref(link.href);
      return href === null ? (
        <span class="md-unsafe-link">
          <Inline tokens={link.tokens} />
        </span>
      ) : (
        <a class="md-link" href={href} rel="noopener noreferrer" target="_blank">
          <Inline tokens={link.tokens} />
        </a>
      );
    }
    case "image": {
      const image = t as Tokens.Image;
      return <span class="md-image">[image: {image.text === "" ? image.href : image.text}]</span>;
    }
    case "text":
    case "escape": {
      const text = t as Tokens.Text;
      return text.tokens === undefined ? <>{decodeEntities(text.text)}</> : <Inline tokens={text.tokens} />;
    }
    default:
      // Inline `html` (and anything unknown) stays literal text.
      return <>{"raw" in t ? t.raw : ""}</>;
  }
}

const ENTITIES: Record<string, string> = { "&amp;": "&", "&lt;": "<", "&gt;": ">", "&quot;": '"', "&#39;": "'" };

/** marked escapes text for HTML output; text nodes need the original characters back. */
function decodeEntities(text: string): string {
  return text.replace(/&(?:amp|lt|gt|quot|#39);/g, (entity) => ENTITIES[entity] ?? entity);
}

export function CodeBlock(props: { readonly code: string; readonly lang: string; readonly closed: boolean; readonly blockId: string }): JSX.Element {
  const [lines, setLines] = createSignal<HighlightResult>(null);
  createEffect(
    () => (props.closed ? { blockId: props.blockId, lang: props.lang, code: props.code } : null),
    (request) => {
      if (request === null) {
        setLines(null);
        return;
      }
      const cached = requestHighlight(request.blockId, request.lang, request.code, (result) => setLines(result));
      setLines(cached ?? null);
    },
  );
  const plain = createMemo(() => props.code.split("\n"));
  return (
    <div class="code-well">
      <div class="code-well-header">
        <span>{props.lang === "" ? "text" : props.lang}</span>
        <Show when={!props.closed}>
          <span class="text-primary">streaming</span>
        </Show>
      </div>
      <pre class="code-well-body">
        <code>
          <Show when={lines()} fallback={<For each={plain()}>{(line) => <span class="code-line">{line}</span>}</For>}>
            {(tokenLines) => (
              <For each={tokenLines()}>
                {(line) => (
                  <span class="code-line">
                    <For each={line}>
                      {(token) => (
                        <span
                          class="shiki-token"
                          style={{
                            "--shiki-light": token.lightColor,
                            "--shiki-dark": token.darkColor,
                            "font-style": (token.fontStyle & 1) === 1 ? "italic" : undefined,
                          }}
                        >
                          {token.content}
                        </span>
                      )}
                    </For>
                  </span>
                )}
              </For>
            )}
          </Show>
        </code>
      </pre>
    </div>
  );
}
