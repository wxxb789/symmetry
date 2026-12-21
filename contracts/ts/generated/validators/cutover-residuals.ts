import * as v from "valibot";
import { cutoverActiveRelayTransferResidual } from "./cutover-active-relay-transfer-residual.ts";
import { cutoverActiveRunResidual } from "./cutover-active-run-residual.ts";
import { cutoverActiveSwitchResidual } from "./cutover-active-switch-residual.ts";
import { cutoverPausingTaskResidual } from "./cutover-pausing-task-residual.ts";
import { cutoverUnsettledGddIntentResidual } from "./cutover-unsettled-gdd-intent-residual.ts";
import { cutoverUnsettledPrReviewResidual } from "./cutover-unsettled-pr-review-residual.ts";
import { cutoverWorktreeClaimResidual } from "./cutover-worktree-claim-residual.ts";

export const cutoverResiduals = v.strictObject({ worktree_claims: v.array(cutoverWorktreeClaimResidual), active_runs: v.array(cutoverActiveRunResidual), active_switch_handoffs: v.array(cutoverActiveSwitchResidual), pausing_tasks: v.array(cutoverPausingTaskResidual), active_relay_transfers: v.array(cutoverActiveRelayTransferResidual), unsettled_gdd_intents: v.array(cutoverUnsettledGddIntentResidual), unsettled_pr_reviews: v.array(cutoverUnsettledPrReviewResidual) });
