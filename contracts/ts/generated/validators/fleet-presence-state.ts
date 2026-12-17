import * as v from "valibot";
import { fleetPresenceMeta } from "./fleet-presence-meta.ts";

export const fleetPresenceState = v.record(v.string(), fleetPresenceMeta);
