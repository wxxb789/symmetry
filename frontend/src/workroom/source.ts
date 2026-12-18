import type { Accessor } from "solid-js";
import type { ConnectionState } from "../lib/workroom-socket.ts";
import type { CommandKind, WorkroomChannel } from "../lib/workroom-channel.ts";
import type { WorkroomView } from "../lib/workroom-store.ts";
import type { EventsPage } from "../lib/wire-schemas.ts";

/** What the Workroom page needs from a live room: the reducer, its projection, commands and history paging. */
export interface WorkroomSource {
  readonly workroomId: string;
  /** Bound task id for HTTP-only driver/switch commands when available. */
  readonly taskId?: string | null;
  readonly channel: WorkroomChannel;
  readonly view: WorkroomView;
  readonly state: Accessor<ConnectionState>;
  readonly send: (kind: CommandKind, payload: Record<string, unknown>, clientMsgId?: string) => string;
  /** The page of frames with seq in [fromSeq, toSeq] and the redaction version it was read at; null when unavailable. */
  readonly history: (fromSeq: number, toSeq: number, signal: AbortSignal) => Promise<EventsPage | null>;
}
