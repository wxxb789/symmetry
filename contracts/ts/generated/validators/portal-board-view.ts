import * as v from "valibot";
import { portalProjectRef } from "./portal-project-ref.ts";
import { portalTaskView } from "./portal-task-view.ts";
import { portalWorkroomSummary } from "./portal-workroom-summary.ts";

export const portalBoardView = v.strictObject({ projects: v.array(portalProjectRef), tasks: v.pipe(v.array(portalTaskView), v.maxLength(200)), has_more: v.boolean(), next_cursor: v.nullable(v.pipe(v.string(), v.check((value) => [...value].length <= 64, "maxLength"))), workrooms: v.pipe(v.array(portalWorkroomSummary), v.maxLength(200)) });
