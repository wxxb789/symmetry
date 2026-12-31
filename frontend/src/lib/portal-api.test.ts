import { describe, expect, it } from "vitest";
import { stubFetch } from "../test-support/http.ts";
import type { ApiResult } from "./api.ts";
import {
  approveHarnessArtifact,
  approveMemoryRevision,
  consentMergeProposal,
  consentRelayTransfer,
  editMemoryNote,
  rejectMemoryRevision,
  supersedeMemoryNote,
} from "./portal-api.ts";

const sha = "a".repeat(64);

describe("decision receipts", () => {
  it.each<[string, string, () => Promise<ApiResult<unknown>>]>([
    [
      "relay consent",
      "/api/v2/relay-transfers/x/consent",
      () => consentRelayTransfer("x", { candidate_oid: sha, file_manifest_sha256: sha, target_instance_id: "i" }),
    ],
    ["memory approve", "/api/v2/archive/memory-revisions/x/approve", () => approveMemoryRevision("x")],
    ["memory reject", "/api/v2/archive/memory-revisions/x/reject", () => rejectMemoryRevision("x")],
    ["memory edit", "/api/v2/archive/memory-notes/x/edit", () => editMemoryNote("x", { title: "t", summary_line: "s", body_markdown: "b" })],
    ["memory supersede", "/api/v2/archive/memory-notes/x/supersede", () => supersedeMemoryNote("x", "y")],
    [
      "harness approval",
      "/api/v2/instances/x/harness/approvals",
      () => approveHarnessArtifact("x", { artifact_id: "a", content_sha256: sha, executable_change_acknowledged: true }),
    ],
    [
      "merge consent",
      "/api/v2/harness/merge-proposals/x/consent",
      () => consentMergeProposal("x", { instance_id: "i", proposal_sha256: sha, consent: true }),
    ],
  ])("surfaces an off-contract %s reply as a wire error", async (_name, url, send) => {
    stubFetch({ [`POST ${url}`]: { ok: true } });
    expect(await send()).toMatchObject({ ok: false, error: { kind: "wire", error: { code: "schema" } } });
  });
});
