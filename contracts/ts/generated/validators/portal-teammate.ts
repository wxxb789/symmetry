import * as v from "valibot";
import { uuid } from "./uuid.ts";

export const portalTeammate = v.strictObject({ id: uuid, display_name: v.string(), email: v.nullable(v.string()) });
