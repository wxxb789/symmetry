/** Vitest setup for both suites: no module or browser state survives a test. */
import { afterEach, vi } from "vitest";
import { setCsrfToken } from "../lib/api.ts";
import { disconnectSharedPortalSocket } from "../lib/workroom-socket.ts";
import { resetArchiveInvalidationBusForTests } from "../sessions/archive-invalidation.ts";

afterEach(() => {
  setCsrfToken(null);
  disconnectSharedPortalSocket();
  resetArchiveInvalidationBusForTests();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  // Node has no page storage (and warns when its experimental global is touched).
  if (typeof document !== "undefined") {
    localStorage.clear();
    sessionStorage.clear();
  }
});
