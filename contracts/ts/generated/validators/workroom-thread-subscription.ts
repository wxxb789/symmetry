import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const workroomThreadSubscription = v.strictObject({ thread_id: uuid, user_id: uuid, subscribed: v.literal(true) });
