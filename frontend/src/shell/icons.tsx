import type { JSX } from "@solidjs/web";

type IconProps = { readonly class?: string; readonly size?: number };

const PATHS = {
  inbox: "M3 13h4l1.5 2h3L13 13h4M3 13l2.2-7.4A1 1 0 0 1 6.2 5h7.6a1 1 0 0 1 1 .6L17 13v3.5a.5.5 0 0 1-.5.5h-13a.5.5 0 0 1-.5-.5z",
  terminal: "M4 6l4 4-4 4M10 15h6",
  layers: "M10 3 3 7l7 4 7-4zM3 11l7 4 7-4",
  history: "M3.5 10a6.5 6.5 0 1 0 2-4.7M3.5 3.5v3h3M10 6.5V10l2.5 1.5",
  server: "M4 4h12v5H4zM4 11h12v5H4zM7 6.5h.01M7 13.5h.01",
  dock: "M3 4h14v12H3zM8 4v12",
  moon: "M15.5 12.5A6.5 6.5 0 0 1 7.5 4.5a6.5 6.5 0 1 0 8 8z",
  sun: "M10 6.5a3.5 3.5 0 1 0 0 7 3.5 3.5 0 0 0 0-7zM10 2v1.5M10 16.5V18M2 10h1.5M16.5 10H18M4.3 4.3l1.1 1.1M14.6 14.6l1.1 1.1M4.3 15.7l1.1-1.1M14.6 5.4l1.1-1.1",
  chevron: "M6 8l4 4 4-4",
  check: "M5 10.5l3 3 7-7",
  arrowDown: "M10 4v12M5 11l5 5 5-5",
  search: "M9 15a6 6 0 1 0 0-12 6 6 0 0 0 0 12zM17 17l-3.6-3.6",
  pause: "M7 5v10M13 5v10",
  text: "M4 6V4h12v2M10 4v12M7.5 16h5",
  logOut: "M8 4H5a1 1 0 0 0-1 1v10a1 1 0 0 0 1 1h3M12 7l3 3-3 3M15 10H8",
  checkCircle: "M10 17a7 7 0 1 0 0-14 7 7 0 0 0 0 14zM7 10.2l2 2 4-4.2",
  moreHorizontal: "M5 10h.01M10 10h.01M15 10h.01",
} as const;

export type IconName = keyof typeof PATHS;

export function Icon(props: IconProps & { readonly name: IconName }): JSX.Element {
  return (
    <svg
      class={props.class}
      width={props.size ?? 16}
      height={props.size ?? 16}
      viewBox="0 0 20 20"
      fill="none"
      stroke="currentColor"
      stroke-width="1.5"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
    >
      <path d={PATHS[props.name]} />
    </svg>
  );
}

/** The Symmetry double-pane glyph. */
export function BrandGlyph(): JSX.Element {
  return (
    <svg width="14" height="14" viewBox="0 0 16 16" fill="none" aria-hidden="true">
      <rect x="1.5" y="2.5" width="5" height="11" rx="1" stroke="var(--color-on-rail)" stroke-width="1.35" />
      <rect x="9.5" y="2.5" width="5" height="11" rx="1" stroke="var(--color-on-rail)" stroke-width="1.35" />
      <line x1="8" y1="1" x2="8" y2="15" stroke="var(--color-primary)" stroke-width="1.3" />
    </svg>
  );
}
