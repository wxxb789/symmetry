import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const workroomCommandAckReply = v.strictObject({ accepted: v.literal(true), command_id: uuid });
