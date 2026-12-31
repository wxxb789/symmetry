import "@typespec/json-schema";
using TypeSpec.JsonSchema;

namespace Symmetry.Protocol;

model WorkroomSnapshot {
  driver: RoomDriverProjection | null;
  worktree_claim: RoomWorktreeClaimProjection | null;
  contract_revision: RoomContractRevisionProjection | null;
  @maxItems(200)
  plan: RoomPlanItem[];
  gdd_stage: RoomGddStageProjection | null;
  @maxItems(32)
  active_runs: RoomActiveRunProjection[];
  @maxItems(32)
  pending_approvals: RoomPendingApprovalProjection[];
  diff: RoomDiffProjection | null;
  @maxItems(100)
  artifacts: RoomArtifactProjection[];
  @maxItems(100)
  recent_events: RoomEventFramePayload[];
  @maxItems(100)
  finalized_turns: RoomActiveTurn[];
  latest_switch: RoomLatestSwitchProjection | null;
}

model WorkroomJoinSnapshotEnvelope {
  schema_version: "symmetry.v2.workroom_join";
  mode: "snapshot";
  workroom_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  state_version: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  @maxItems(256)
  active_turns: RoomActiveTurn[];
  snapshot: WorkroomSnapshot;
}

model WorkroomJoinDeltaEnvelope {
  schema_version: "symmetry.v2.workroom_join";
  mode: "delta";
  workroom_id: Uuid;
  @minValue(0)
  @maxValue(9007199254740991)
  room_seq: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  state_version: int64;
  @minValue(0)
  @maxValue(9007199254740991)
  redaction_version: int64;
  @maxItems(256)
  active_turns: RoomActiveTurn[];
  @maxItems(500)
  events: RoomEventFramePayload[];
  "projection": RoomProjection;
}

@jsonSchema
union WorkroomJoinResponse {
  snapshot: WorkroomJoinSnapshotEnvelope,
  delta: WorkroomJoinDeltaEnvelope,
}
