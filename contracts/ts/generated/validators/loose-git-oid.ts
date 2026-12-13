import * as v from "valibot";

export const looseGitOid = v.pipe(v.string(), v.regex(new RegExp("^([0-9a-f]{40}|[0-9a-f]{64}|)$")));
