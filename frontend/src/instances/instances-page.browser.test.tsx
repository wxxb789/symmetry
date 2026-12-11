import { cleanup, render } from "@solidjs/testing-library";
import { createSignal, flush } from "solid-js";
import { afterEach, expect, it } from "vitest";
import type { FleetResponse } from "../lib/portal-schemas.ts";
import { FIXTURE_USER } from "../workroom/fixture-workroom.tsx";
import { InstancesFleetView } from "./instances-page.tsx";

afterEach(cleanup);

async function settle(ms = 30): Promise<void> {
  flush();
  const { promise, resolve } = Promise.withResolvers<undefined>();
  setTimeout(resolve, ms);
  await promise;
}

function fleet(): FleetResponse {
  return {
    team_id: "team-live",
    instances: [
      {
        instance_id: "inst-1",
        owner_user_id: FIXTURE_USER.id,
        member_name: "Alice Example",
        instance_kind: "member",
        hostname: "e2e-daemon",
        os: "linux",
        arch: "amd64",
        status: "active",
        online: true,
        presence_state: "online",
        bundle_revision_id: null,
        bundle_revision: null,
        manifest_sha256: null,
        drift_count: 0,
        drift: {},
        provenance: [],
        harnesses: [],
        reported_at: null,
      },
    ],
    revisions: [],
    current_bundle: null,
    pending_approvals: [],
    merge_proposals: [],
  };
}

it("turns the instance offline from live Fleet Presence before any fleet refetch", async () => {
  const [live, setLive] = createSignal<ReadonlySet<string> | null>(new Set(["inst-1"]));
  render(() => (
    <InstancesFleetView
      data={fleet()}
      loading={false}
      error={null}
      statusMessage={null}
      presenceStatus="live"
      liveOnlineIds={live()}
      currentUserId={FIXTURE_USER.id}
      onApproveArtifact={() => undefined}
      onConsentProposal={() => undefined}
    />
  ));
  await settle();
  expect(document.body.textContent).toContain("1 online · 0 disconnected");
  expect(document.querySelectorAll("tr")[1]?.textContent).toContain("online");

  setLive(new Set<string>());
  await settle();
  expect(document.body.textContent).toContain("0 online · 1 disconnected");
  expect(document.querySelectorAll("tr")[1]?.textContent).toContain("disconnected");
});
