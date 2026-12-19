import * as v from "valibot";
import { runCommandFramePayload } from "./run-command-frame-payload.ts";

export const workroomCommandList = v.strictObject({ commands: v.pipe(v.array(runCommandFramePayload), v.maxLength(256)) });
