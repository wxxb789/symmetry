// localStorage persistence for view preferences (theme, split width, text scale,
// composer drafts, scroll offsets). Storage can be unavailable (privacy modes,
// quota); preferences are best-effort and never block the UI.
const PREFIX = "symmetry:";

export function readPreference(key: string): string | null {
  try {
    return window.localStorage.getItem(PREFIX + key);
  } catch {
    return null;
  }
}

export function writePreference(key: string, value: string | null): void {
  try {
    if (value === null) window.localStorage.removeItem(PREFIX + key);
    else window.localStorage.setItem(PREFIX + key, value);
  } catch {
    // Quota or privacy mode: the preference simply does not persist.
  }
}
