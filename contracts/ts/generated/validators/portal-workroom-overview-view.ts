import * as v from "valibot";
import { executionMode } from "./execution-mode.ts";
import { looseGitOid } from "./loose-git-oid.ts";
import { portalActiveRun } from "./portal-active-run.ts";
import { portalAllowedActions } from "./portal-allowed-actions.ts";
import { portalOwnedInstance } from "./portal-owned-instance.ts";
import { portalPendingApproval } from "./portal-pending-approval.ts";
import { portalRelayTransferSummary } from "./portal-relay-transfer-summary.ts";
import { portalTeammate } from "./portal-teammate.ts";
import { uuid } from "./uuid.ts";

export const portalWorkroomOverviewView = v.strictObject({ workroom_id: uuid, task_id: v.optional(v.nullable(uuid)), project_id: uuid, project_slug: v.optional(v.nullable(v.string())), reference: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 64, "maxLength")), title: v.pipe(v.string(), v.check((value) => [...value].length <= 240, "maxLength")), state: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), execution_mode: executionMode, mode_generation: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), driver_user_id: v.optional(v.nullable(uuid)), driver_name: v.optional(v.nullable(v.string())), driver_revision: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), state_version: v.pipe(v.number(), v.integer(), v.minValue(1), v.maxValue(9007199254740991)), allowed_actions: portalAllowedActions, host_instance_id: v.optional(v.nullable(uuid)), host_hostname: v.optional(v.nullable(v.string())), default_agent_profile: v.pipe(v.string(), v.check((value) => [...value].length >= 1, "minLength"), v.check((value) => [...value].length <= 32, "maxLength")), relay_transfers: v.pipe(v.array(portalRelayTransferSummary), v.maxLength(32)), teammates: v.pipe(v.array(portalTeammate), v.maxLength(200)), owned_instances: v.pipe(v.array(portalOwnedInstance), v.maxLength(32)), gdd_stage_subject_oid: v.optional(v.nullable(looseGitOid)), active_runs: v.pipe(v.array(portalActiveRun), v.maxLength(32)), pending_approvals: v.pipe(v.array(portalPendingApproval), v.maxLength(32)) });
