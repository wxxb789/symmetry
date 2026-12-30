import * as v from "valibot";
import type { ApiError, ApiResult } from "./api.ts";
import { wireErrorCode } from "./protocol.ts";
import { uuidv7 } from "./uuidv7.ts";
import { decodeWireValue } from "./wire-json.ts";
import {
  ApproveToolRequest,
  DriverRequest,
  PauseTakeoverRequest,
  PostMessageRequest,
  RedactEventRequest,
  RoomEvent,
  RunDriverReceipt,
  SwitchAgentRequest,
  TaskSwitchReceipt,
  UpdatePlanItemRequest,
  WireError,
  WorkroomApprovalReply,
  WorkroomMutationAck,
  WorkroomPlanReply,
  WorkroomRedactReceipt,
  type CommandReceipt,
  type CommandRejection,
  type DriverState,
  type PlanItem,
} from "./contract.ts";
import type { CommandEntry, CommandKind, WorkroomChannel } from "./workroom-channel.ts";
import type { WorkroomView } from "./workroom-store.ts";

/** Control creates every Task at `driver_revision` 1 and `mode_generation` 1; a room without a driver projects neither. */
const INITIAL_FENCE = 1;

export type PushReply = { readonly status: "ok" | "error"; readonly reply: unknown } | { readonly status: "timeout" };

/** The command half of a room transport: how one room's commands leave the browser. */
export interface CommandTransport {
  /** POSTs a same-origin command; resolves null when the room is gone and the outcome must be ignored. */
  readonly post: <S extends v.GenericSchema>(url: string, reply: S, body: unknown) => Promise<ApiResult<v.InferOutput<S>> | null>;
  /** Pushes a channel command and reports one reply; having no channel reads as a timeout. */
  readonly push: (event: CommandKind, payload: object, settle: (reply: PushReply) => void) => void;
}

/**
 * Operator intents for one Workroom. Every intent follows the same rule: while its previous command is
 * `pending` it does nothing, while that command is `unknown` it resends the original payload under the same
 * `client_msg_id`, and otherwise it builds a new command with fences read from the current projection.
 * The accessors are reactive and return the command an intent would act on.
 */
export interface RoomCommands {
  /** Posts a new message and returns its `client_msg_id`; the composer owns that identity until it settles. */
  readonly postMessage: (body: string) => string;
  /** Re-registers a message posted by an earlier mount whose receipt never arrived. */
  readonly restoreMessage: (clientMsgId: string, body: string) => void;
  /** Resends an `unknown` command's original payload under its original id; otherwise does nothing. */
  readonly retry: (clientMsgId: string) => void;
  /** Treats both takeover kinds as one command: an `unknown` pause is resent instead of taking the driver seat anew. */
  readonly takeDriver: () => void;
  readonly pauseTakeover: () => void;
  /** Hands the worktree's current writer run to `toAgentProfile`; a new switch needs such a run. */
  readonly switchAgent: (toAgentProfile: string) => void;
  readonly redactEvent: (seq: number) => void;
  readonly decideApproval: (approvalId: string, decision: "approved" | "rejected") => void;
  readonly togglePlanItem: (item: PlanItem) => void;
  readonly command: (clientMsgId: string) => CommandEntry | undefined;
  /** The newest command of `kind`, whatever its status. */
  readonly latest: (kind: CommandKind) => CommandEntry | undefined;
  /** The newest takeover of either kind. */
  readonly takeover: () => CommandEntry | undefined;
  /** The unresolved (`pending` or `unknown`) decision for one approval request. */
  readonly approval: (approvalId: string) => CommandEntry | undefined;
  /** The unresolved update for one plan item. */
  readonly planItem: (itemKey: string) => CommandEntry | undefined;
  /** The unresolved redaction of one event. */
  readonly redaction: (seq: number) => CommandEntry | undefined;
  /** The driver fence for mutations that travel outside the command log (worktree bind); not a display value. */
  readonly driverRevision: () => number;
}

export interface RoomCommandsOptions {
  readonly workroomId: string;
  /** The bound task for the driver and switch endpoints, once known. */
  readonly taskId: () => string | null;
  readonly channel: WorkroomChannel;
  readonly view: Pick<WorkroomView, "commands" | "driver">;
  /** Projects the command log into the view after a change. */
  readonly sync: () => void;
  readonly transport: CommandTransport;
}

type Payload = Readonly<Record<string, unknown>>;
type ReceiptFields = Omit<CommandReceipt, "client_msg_id" | "status">;
/** A receipt, a typed rejection, or null when whether Control applied the command is unknown. */
type Outcome = CommandReceipt | CommandRejection | null;

interface Delivery {
  readonly workroomId: string;
  readonly clientMsgId: string;
  readonly payload: Payload;
  readonly transport: CommandTransport;
  /** Records the outcome; `followUp` applies what else the reply carried before the view syncs. */
  readonly settle: (outcome: Outcome, followUp?: (channel: WorkroomChannel) => void) => void;
}

/** Sends one command; returns a code when the command is refused locally and never leaves the browser. */
type Route = (delivery: Delivery) => "invalid_request" | "invalid_param" | undefined;

const accepted = (clientMsgId: string, fields: ReceiptFields): CommandReceipt => ({
  client_msg_id: clientMsgId,
  status: "accepted",
  ...fields,
});

function rejected(clientMsgId: string, reply: unknown): CommandRejection | null {
  const decoded = decodeWireValue(WireError, reply);
  if (!decoded.ok) return null;
  return {
    client_msg_id: clientMsgId,
    error: decoded.data.error,
    ...(decoded.data.detail === undefined ? {} : { message: decoded.data.detail }),
  };
}

function rejectedByHttp(clientMsgId: string, error: ApiError): CommandRejection | null {
  if (error.kind !== "http") return null;
  const typed = rejected(clientMsgId, error.body);
  if (typed !== null) return typed;
  const code = wireErrorCode(error.body);
  return code === null ? null : { client_msg_id: clientMsgId, error: code };
}

/** A command pushed on the room channel under its own kind as the event name. */
function pushed<R extends v.GenericSchema>(spec: {
  readonly event: CommandKind;
  readonly request: v.GenericSchema<unknown, object>;
  /** The wire field that carries the command id. */
  readonly idField: "client_msg_id" | "client_command_id";
  readonly reply: R;
  /** Null when the reply does not answer this command. */
  readonly receipt: (reply: v.InferOutput<R>, delivery: Delivery) => ReceiptFields | null;
}): Route {
  return (delivery) => {
    const { clientMsgId, payload, settle } = delivery;
    const request = decodeWireValue(spec.request, { ...payload, [spec.idField]: clientMsgId });
    if (!request.ok) return "invalid_request";
    delivery.transport.push(spec.event, request.data, (answer) => {
      if (answer.status === "timeout") {
        settle(null);
      } else if (answer.status === "error") {
        settle(rejected(clientMsgId, answer.reply));
      } else {
        const decoded = decodeWireValue(spec.reply, answer.reply);
        const fields = decoded.ok ? spec.receipt(decoded.data, delivery) : null;
        settle(fields === null ? null : accepted(clientMsgId, fields));
      }
    });
    return undefined;
  };
}

/** A command with an HTTP endpoint; `url` is null when the payload does not name a valid target. */
function posted<R extends v.GenericSchema>(spec: {
  readonly request: v.GenericSchema<unknown, object>;
  readonly url: (payload: Payload, workroomId: string) => string | null;
  readonly reply: R;
  readonly receipt: (reply: v.InferOutput<R>) => ReceiptFields;
  readonly applied?: (reply: v.InferOutput<R>, channel: WorkroomChannel) => void;
}): Route {
  return ({ workroomId, clientMsgId, payload, transport, settle }) => {
    const url = spec.url(payload, workroomId);
    if (url === null) return "invalid_param";
    const request = decodeWireValue(spec.request, { ...payload, client_command_id: clientMsgId });
    if (!request.ok) return "invalid_request";
    void transport
      .post(url, spec.reply, request.data)
      .then((result) => {
        if (result === null) return;
        if (!result.ok) {
          settle(rejectedByHttp(clientMsgId, result.error));
          return;
        }
        settle(accepted(clientMsgId, spec.receipt(result.data)), (channel) => spec.applied?.(result.data, channel));
      })
      .catch(() => settle(null));
    return undefined;
  };
}

const taskUrl =
  (action: "driver" | "pause-takeover" | "switch") =>
  (payload: Payload): string | null => {
    const taskId = payload["task_id"];
    return typeof taskId === "string" ? `/api/v2/tasks/${encodeURIComponent(taskId)}/${action}` : null;
  };

function eventSeq(event: unknown): number | null {
  const decoded = decodeWireValue(RoomEvent, event);
  return decoded.ok ? decoded.data.seq : null;
}

const driverReceipt = (reply: v.InferOutput<typeof RunDriverReceipt>): ReceiptFields => ({
  seq: eventSeq(reply.event) ?? reply.event_seq,
  replayed: reply.replayed,
});

const ROUTES: Readonly<Record<CommandKind, Route>> = {
  post_message: pushed({
    event: "post_message",
    request: PostMessageRequest,
    idField: "client_msg_id",
    reply: WorkroomMutationAck,
    receipt: (ack, { clientMsgId }) =>
      ack.client_msg_id != null && ack.client_msg_id !== clientMsgId ? null : { seq: ack.seq, replayed: ack.replayed },
  }),
  approve_tool: pushed({
    event: "approve_tool",
    request: ApproveToolRequest,
    idField: "client_command_id",
    reply: WorkroomApprovalReply,
    receipt: (reply, { payload }) =>
      reply.approval_id === payload["approval_request_id"] ? { seq: reply.event?.seq ?? null, replayed: reply.replayed } : null,
  }),
  update_plan_item: pushed({
    event: "update_plan_item",
    request: UpdatePlanItemRequest,
    idField: "client_command_id",
    reply: WorkroomPlanReply,
    receipt: (reply) => ({ seq: reply.event_seq, replayed: reply.replayed }),
  }),
  take_driver: posted({ request: DriverRequest, url: taskUrl("driver"), reply: RunDriverReceipt, receipt: driverReceipt }),
  pause_takeover: posted({
    request: PauseTakeoverRequest,
    url: taskUrl("pause-takeover"),
    reply: RunDriverReceipt,
    receipt: driverReceipt,
  }),
  switch_agent: posted({
    request: SwitchAgentRequest,
    url: taskUrl("switch"),
    reply: TaskSwitchReceipt,
    receipt: (reply) => ({ seq: eventSeq(reply.event), switch_id: reply.switch_id, replayed: reply.replayed }),
  }),
  redact_event: posted({
    request: RedactEventRequest,
    url: (payload, workroomId) => {
      const seq = payload["seq"];
      if (typeof seq !== "number" || !Number.isSafeInteger(seq) || seq < 1) return null;
      return `/api/v2/workrooms/${encodeURIComponent(workroomId)}/events/${String(seq)}/redact`;
    },
    reply: WorkroomRedactReceipt,
    receipt: (reply) => ({ seq: reply.event?.seq ?? null, replayed: reply.replayed }),
    applied: (reply, channel) => channel.noteRedactionVersion(reply.redaction_version),
  }),
};

const isTakeover = (entry: CommandEntry): boolean => entry.kind === "take_driver" || entry.kind === "pause_takeover";

/** Matches the unresolved command of `kind` aimed at the target named by `payload[field]`. */
const unresolved =
  (kind: CommandKind, field: string, target: unknown) =>
  (entry: CommandEntry): boolean =>
    entry.kind === kind && (entry.status === "pending" || entry.status === "unknown") && entry.payload[field] === target;

const revisionOf = (driver: DriverState | null): number => driver?.driver_revision ?? INITIAL_FENCE;

export function createRoomCommands(options: RoomCommandsOptions): RoomCommands {
  const { workroomId, channel, view, sync, transport } = options;

  const dispatch = (kind: CommandKind, clientMsgId: string, payload: Payload): void => {
    const entry = channel.beginCommand(kind, clientMsgId, payload);
    sync();
    const settle: Delivery["settle"] = (outcome, followUp) => {
      if (outcome === null) channel.commandTimedOut(clientMsgId);
      else if ("status" in outcome) channel.commandAccepted(outcome);
      else channel.commandRejected(outcome);
      followUp?.(channel);
      sync();
    };
    const refused = ROUTES[kind]({ workroomId, clientMsgId, payload: entry.payload, transport, settle });
    if (refused !== undefined) settle({ client_msg_id: clientMsgId, error: refused });
  };

  const retry = (clientMsgId: string): void => {
    const entry = channel.commands.get(clientMsgId);
    if (entry?.status === "unknown") dispatch(entry.kind, clientMsgId, entry.payload);
  };

  /** The reducer's log, current even before the view's signals flush. */
  const logged = (match: (entry: CommandEntry) => boolean): CommandEntry | undefined => [...channel.commands.values()].findLast(match);

  /** The one resend-or-new rule; `build` returns null when the projection cannot support a new command. */
  const submit = (kind: CommandKind, previous: CommandEntry | undefined, build: () => Payload | null): void => {
    if (previous?.status === "pending") return;
    if (previous?.status === "unknown") {
      retry(previous.clientMsgId);
      return;
    }
    const payload = build();
    if (payload !== null) dispatch(kind, uuidv7(), payload);
  };

  const task = (): Payload => {
    const taskId = options.taskId();
    return taskId === null ? {} : { task_id: taskId };
  };

  return {
    postMessage: (body) => {
      const clientMsgId = uuidv7();
      dispatch("post_message", clientMsgId, { body });
      return clientMsgId;
    },
    restoreMessage: (clientMsgId, body) => {
      channel.restoreCommand("post_message", clientMsgId, { body });
      sync();
    },
    retry,
    takeDriver: () =>
      submit("take_driver", logged(isTakeover), () => {
        const driverUserId = channel.driver?.driver_user_id ?? null;
        return {
          ...task(),
          ...(driverUserId === null ? {} : { expected_driver_user_id: driverUserId }),
          expected_driver_revision: revisionOf(channel.driver),
        };
      }),
    pauseTakeover: () =>
      submit("pause_takeover", logged((entry) => entry.kind === "pause_takeover"), () => ({
        ...task(),
        expected_driver_revision: revisionOf(channel.driver),
        expected_mode_generation: channel.driver?.mode_generation ?? INITIAL_FENCE,
      })),
    switchAgent: (toAgentProfile) =>
      submit("switch_agent", logged((entry) => entry.kind === "switch_agent"), () => {
        const fromRunId = channel.worktreeClaim?.owner_run_id ?? null;
        if (fromRunId === null) return null;
        return {
          ...task(),
          from_run_id: fromRunId,
          to_agent_profile: toAgentProfile,
          expected_driver_revision: revisionOf(channel.driver),
        };
      }),
    redactEvent: (seq) => submit("redact_event", logged(unresolved("redact_event", "seq", seq)), () => ({ seq })),
    decideApproval: (approvalId, decision) =>
      submit("approve_tool", logged(unresolved("approve_tool", "approval_request_id", approvalId)), () => ({
        approval_request_id: approvalId,
        decision,
      })),
    togglePlanItem: (item) =>
      submit("update_plan_item", logged(unresolved("update_plan_item", "item_key", item.item_key)), () => ({
        item_key: item.item_key,
        state: item.state === "done" ? "pending" : "done",
      })),
    command: (clientMsgId) => view.commands().find((entry) => entry.clientMsgId === clientMsgId),
    latest: (kind) => view.commands().findLast((entry) => entry.kind === kind),
    takeover: () => view.commands().findLast(isTakeover),
    approval: (approvalId) => view.commands().findLast(unresolved("approve_tool", "approval_request_id", approvalId)),
    planItem: (itemKey) => view.commands().findLast(unresolved("update_plan_item", "item_key", itemKey)),
    redaction: (seq) => view.commands().findLast(unresolved("redact_event", "seq", seq)),
    driverRevision: () => revisionOf(view.driver()),
  };
}
