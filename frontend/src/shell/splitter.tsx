import type { JSX } from "@solidjs/web";
import { useContext } from "solid-js";
import { INSPECTOR_MAX, INSPECTOR_MIN, ShellContext } from "./shell-state.ts";

export const DRAG_SLOP_PX = 4;
export const COLLAPSE_BELOW_PX = 260;
export const REOPEN_ABOVE_PX = 290;
export const SPRING_RESET_MS = 240;

export interface DragFrame {
  readonly open: boolean;
  readonly width: number;
}

/** One pointer step of a drag that started at `startWidth` (pure; unit-tested). */
export function dragStep(previous: DragFrame, startWidth: number, deltaX: number): DragFrame {
  const raw = startWidth - deltaX;
  if (previous.open && raw < COLLAPSE_BELOW_PX) return { open: false, width: previous.width };
  if (!previous.open && raw <= REOPEN_ABOVE_PX) return previous;
  return { open: true, width: Math.min(INSPECTOR_MAX, Math.max(INSPECTOR_MIN, raw)) };
}

export function InspectorSplitter(props: { readonly onSpringReset: () => void }): JSX.Element {
  const shell = useContext(ShellContext);
  let drag: { pointerId: number; startX: number; startWidth: number; active: boolean; before: DragFrame } | null = null;

  const restore = (frame: DragFrame): void => {
    shell.setInspectorOpen(frame.open);
    if (frame.open) shell.setInspectorWidth(frame.width);
  };

  const onPointerDown = (event: PointerEvent & { currentTarget: HTMLDivElement }): void => {
    if (event.button !== 0) return;
    const before = { open: shell.inspectorOpen(), width: shell.inspectorWidth() };
    drag = { pointerId: event.pointerId, startX: event.clientX, startWidth: before.open ? before.width : 0, active: false, before };
    event.currentTarget.setPointerCapture(event.pointerId);
  };
  const onPointerMove = (event: PointerEvent): void => {
    if (drag?.pointerId !== event.pointerId) return;
    const deltaX = event.clientX - drag.startX;
    if (!drag.active && Math.abs(deltaX) < DRAG_SLOP_PX) return;
    drag.active = true;
    const next = dragStep({ open: shell.inspectorOpen(), width: shell.inspectorWidth() }, drag.startWidth, deltaX);
    restore(next);
  };
  const end = (event: PointerEvent & { currentTarget: HTMLDivElement }, cancelled: boolean): void => {
    if (drag?.pointerId !== event.pointerId) return;
    if (cancelled) restore(drag.before);
    if (event.currentTarget.hasPointerCapture(event.pointerId)) event.currentTarget.releasePointerCapture(event.pointerId);
    drag = null;
  };
  // The announced range is 0 (collapsed) plus INSPECTOR_MIN..INSPECTOR_MAX: growing a collapsed pane
  // opens it at the minimum, shrinking below the minimum collapses it.
  const onKeyDown = (event: KeyboardEvent): void => {
    const step = event.shiftKey ? 64 : 16;
    const open = shell.inspectorOpen();
    if (event.key === "ArrowLeft") {
      if (open) shell.setInspectorWidth(shell.inspectorWidth() + step);
      else {
        shell.setInspectorWidth(INSPECTOR_MIN);
        shell.setInspectorOpen(true);
      }
    } else if (event.key === "ArrowRight") {
      if (open && shell.inspectorWidth() - step < INSPECTOR_MIN) shell.setInspectorOpen(false);
      else if (open) shell.setInspectorWidth(shell.inspectorWidth() - step);
    } else if (event.key === "Enter") shell.setInspectorOpen(!open);
    else if (event.key === "Home") props.onSpringReset();
    else return;
    event.preventDefault();
  };

  return (
    <div
      role="separator"
      tabindex="0"
      aria-orientation="vertical"
      aria-label="Resize inspector"
      aria-valuemin={0}
      aria-valuemax={INSPECTOR_MAX}
      aria-valuenow={shell.inspectorOpen() ? shell.inspectorWidth() : 0}
      aria-valuetext={shell.inspectorOpen() ? `${String(shell.inspectorWidth())} px` : "Collapsed"}
      class="group relative z-10 flex w-px shrink-0 cursor-col-resize touch-none items-center justify-center bg-hairline outline-offset-0 before:absolute before:inset-y-0 before:-left-1.5 before:-right-1.5 before:content-['']"
      onPointerDown={onPointerDown}
      onPointerMove={onPointerMove}
      onPointerUp={(event) => end(event, false)}
      onPointerCancel={(event) => end(event, true)}
      onLostPointerCapture={() => {
        drag = null;
      }}
      onDblClick={() => props.onSpringReset()}
      onKeyDown={onKeyDown}
    >
      <div class="h-8 w-1 rounded-full bg-hairline transition-colors duration-spring ease-spring group-hover:bg-primary group-focus-visible:bg-primary" />
    </div>
  );
}
