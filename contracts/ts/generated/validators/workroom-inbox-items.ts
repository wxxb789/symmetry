import * as v from "valibot";
import { workroomInboxItem } from "./workroom-inbox-item.ts";

export const workroomInboxItems = v.array(workroomInboxItem);
