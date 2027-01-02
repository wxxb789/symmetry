/** Browser-only setup: the real stylesheet without motion, and every rendered tree and page storage are cleared after its test. */
import { cleanup } from "@solidjs/testing-library";
import { afterEach } from "vitest";
import "../styles/app.css";

afterEach(() => {
  cleanup();
  localStorage.clear();
  sessionStorage.clear();
});

// No test asserts motion. Without it clicks need not wait for elements to settle, and axe samples final colours.
const still = document.createElement("style");
still.textContent = "*, *::before, *::after { transition: none !important; animation-duration: 0s !important; }";
document.head.append(still);
