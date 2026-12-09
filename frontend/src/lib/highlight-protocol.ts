export interface HighlightToken {
  readonly content: string;
  readonly lightColor: string;
  readonly darkColor: string;
  readonly fontStyle: number;
}
export type TokenLine = readonly HighlightToken[];
export interface HighlightRequest {
  readonly id: number;
  readonly lang: string;
  readonly code: string;
}
export interface HighlightResponse {
  readonly id: number;
  readonly lines: readonly TokenLine[] | null;
}
