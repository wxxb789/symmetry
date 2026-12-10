import type { JSX } from "@solidjs/web";
import { onSettled } from "solid-js";
import {
  Popover,
  PopoverClose,
  PopoverContent,
  PopoverDescription,
  PopoverTitle,
  PopoverTrigger,
  createPopoverController,
} from "@ui-sdk/solid/popover";

export { Popover, PopoverClose, PopoverDescription, PopoverTitle, PopoverTrigger, createPopoverController };
export type { PopoverController } from "@ui-sdk/solid/popover";

/** Dwell before a hover opens a popover or citation (frontend-solid2-ui-dx.md §3.1). */
export const HOVER_INTENT_MS = 160;
/** Pointer speed (px/ms) above which the pointer is passing through, not aiming. */
export const HOVER_INTENT_MAX_SPEED = 0.35;

export interface PopoverSurfaceProps {
  readonly class?: JSX.ClassValue;
  readonly children?: JSX.Element;
  readonly side?: "top" | "bottom" | "left" | "right";
  readonly align?: "start" | "center" | "end";
}

export function PopoverSurface(props: PopoverSurfaceProps): JSX.Element {
  return (
    <PopoverContent class={["sym-popover", props.class]} side={props.side ?? "bottom"} align={props.align ?? "start"} sideOffset={8}>
      {props.children}
    </PopoverContent>
  );
}

/**
 * Hover intent for a popover trigger: opens after the pointer rests for 160 ms
 * while moving slower than HOVER_INTENT_MAX_SPEED, so a pointer sweeping across a
 * list of citations opens nothing. Click, keyboard and touch stay with the trigger.
 */
export function hoverIntent(controller: { open: () => unknown; isOpen: () => boolean }): (el: HTMLElement) => void {
  let element: HTMLElement | undefined;
  onSettled(() => {
    const target = element;
    if (target === undefined) return;
    let timer: number | undefined;
    let last: { x: number; y: number; t: number } | undefined;
    const arm = (): void => {
      window.clearTimeout(timer);
      timer = window.setTimeout(() => {
        if (!controller.isOpen()) void controller.open();
      }, HOVER_INTENT_MS);
    };
    const onMove = (event: PointerEvent): void => {
      if (event.pointerType !== "mouse") return;
      const now = { x: event.clientX, y: event.clientY, t: event.timeStamp };
      const previous = last;
      last = now;
      if (previous === undefined) {
        arm();
        return;
      }
      const elapsed = Math.max(1, now.t - previous.t);
      const speed = Math.hypot(now.x - previous.x, now.y - previous.y) / elapsed;
      if (speed > HOVER_INTENT_MAX_SPEED) window.clearTimeout(timer);
      else arm();
    };
    const onLeave = (): void => {
      window.clearTimeout(timer);
      last = undefined;
    };
    target.addEventListener("pointermove", onMove);
    target.addEventListener("pointerleave", onLeave);
    return () => {
      window.clearTimeout(timer);
      target.removeEventListener("pointermove", onMove);
      target.removeEventListener("pointerleave", onLeave);
    };
  });
  return (el) => {
    element = el;
  };
}
