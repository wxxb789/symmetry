import type { JSX } from "@solidjs/web";
import {
  Dialog,
  DialogBackdrop,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogShortcut,
  DialogTitle,
  DialogTrigger,
  createDialogController,
} from "@ui-sdk/solid/dialog";

export { Dialog, DialogClose, DialogShortcut, DialogTrigger, createDialogController };
export type { DialogController, DialogOpenChangeDetails } from "@ui-sdk/solid/dialog";

export interface DialogSurfaceProps {
  readonly title: string;
  readonly description?: string;
  /** Visually hide the title while keeping it as the accessible name. */
  readonly hideTitle?: boolean;
  readonly class?: JSX.ClassValue;
  readonly children?: JSX.Element;
  readonly initialFocus?: string;
}

/** Backdrop plus a milled-glass content surface with a title and optional description. */
export function DialogSurface(props: DialogSurfaceProps): JSX.Element {
  return (
    <>
      <DialogBackdrop class="sym-backdrop" />
      <DialogContent class={["sym-dialog", props.class]} initialFocus={props.initialFocus ?? "auto"}>
        <DialogTitle class={{ "sym-dialog-title": true, "sr-only": props.hideTitle === true }}>{props.title}</DialogTitle>
        {props.description === undefined ? null : (
          <DialogDescription class="sym-dialog-description">{props.description}</DialogDescription>
        )}
        {props.children}
      </DialogContent>
    </>
  );
}
