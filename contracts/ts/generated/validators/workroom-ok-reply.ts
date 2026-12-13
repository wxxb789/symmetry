import * as v from "valibot";
import { operationAck } from "./operation-ack.ts";
import { runDriverReceipt } from "./run-driver-receipt.ts";
import { taskSwitchReceipt } from "./task-switch-receipt.ts";
import { workroomApprovalReply } from "./workroom-approval-reply.ts";
import { workroomCommandList } from "./workroom-command-list.ts";
import { workroomDiffProjectionReceipt } from "./workroom-diff-projection-receipt.ts";
import { workroomJoin } from "./workroom-join.ts";
import { workroomMutationAck } from "./workroom-mutation-ack.ts";
import { workroomPlanReply } from "./workroom-plan-reply.ts";
import { workroomRedactReceipt } from "./workroom-redact-receipt.ts";
import { workroomSwitchLookup } from "./workroom-switch-lookup.ts";

export const workroomOkReply = v.union([operationAck, workroomMutationAck, runDriverReceipt, taskSwitchReceipt, workroomSwitchLookup, workroomCommandList, workroomJoin, workroomRedactReceipt, workroomDiffProjectionReceipt, workroomApprovalReply, workroomPlanReply]);
