import * as v from "valibot";

export const executionMode = v.picklist(["interactive", "gdd", "trigger"]);
