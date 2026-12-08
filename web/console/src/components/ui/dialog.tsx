import * as React from "react";
import * as DialogPrimitive from "@radix-ui/react-dialog";
import { X } from "lucide-react";

import { cn } from "@/lib/cn";

import { usePortalContainer } from "./portal";

export const Dialog = DialogPrimitive.Root;
export const DialogTrigger = DialogPrimitive.Trigger;
export const DialogClose = DialogPrimitive.Close;

export function DialogContent({
  className,
  children,
  showClose = true,
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Content> & { showClose?: boolean }) {
  const container = usePortalContainer();
  return (
    <DialogPrimitive.Portal container={container}>
      <DialogPrimitive.Overlay className="zke-overlay-motion fixed inset-0 z-1000 bg-black/35 backdrop-blur-[1px]" />
      <DialogPrimitive.Content
        className={cn(
          "zke-dialog-motion fixed top-1/2 left-1/2 z-1001 w-[min(520px,calc(100vw-2rem))] -translate-x-1/2 -translate-y-1/2",
          // A dialog is portalled to the body, so it has no container to ask
          // about and is sized against the viewport instead. It declares one for
          // whatever is inside it: a form laid out in a dialog is inside a box
          // 358px wide on a phone, and that box is what it has to answer to.
          "rounded-window border-border bg-surface shadow-window-focused @container border p-4 sm:p-6",
          // `dvh`, not `vh`: on a phone `100vh` is the height the page would have
          // with the browser chrome retracted, so a dialog capped against it is
          // capped against space that is not on screen and loses its own footer
          // under the address bar.
          //
          // The box scrolls as a whole, while the header and footer pin
          // themselves with `sticky` (see DialogHeader/DialogFooter). That keeps
          // the title and the submit buttons on screen on a short window without
          // introducing a second scroll container that would fight this one.
          "max-h-[calc(100dvh-4rem)] overflow-y-auto overscroll-contain",
          className,
        )}
        {...props}
      >
        {showClose ? (
          /*
           * The close button used to be absolutely positioned inside this
           * scrolling box, so it scrolled away with the content. This
           * zero-height sticky wrapper travels with the scrollport instead. Its
           * child sits at the same 16px inset as before: on the narrow padding
           * that is the content edge, and on the wider one the small negative
           * offset reaches back over the extra padding without moving the
           * wrapper itself.
           */
          <div className="pointer-events-none sticky top-0 z-20 h-0">
            <DialogPrimitive.Close
              className="zke-focus text-subtle-foreground hover:bg-surface-muted hover:text-foreground rounded-control pointer-events-auto absolute top-0 right-0 border border-transparent p-1 transition-colors sm:-top-2 sm:-right-2"
              aria-label="关闭"
            >
              <X className="size-4" />
            </DialogPrimitive.Close>
          </div>
        ) : null}
        {children}
      </DialogPrimitive.Content>
    </DialogPrimitive.Portal>
  );
}

/**
 * Whether a modal dialog is on screen right now.
 *
 * AIOps uses this before taking the workspace for an automatically followed
 * view: covering an open confirmation would hide the question being asked.
 * Dialogs in hidden workspace panels are ignored — their portal host carries
 * `hidden`, and they are not what the operator is looking at.
 */
export function hasOpenModalDialog(): boolean {
  if (typeof document === "undefined") {
    return false;
  }
  return Array.from(
    document.querySelectorAll<HTMLElement>(
      '[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"]',
    ),
  ).some((dialog) => !dialog.closest("[hidden]"));
}

export function DialogHeader({
  className,
  sticky = true,
  ...props
}: React.ComponentProps<"div"> & { sticky?: boolean }) {
  return (
    <div
      className={cn(
        "flex flex-col gap-1.5 pr-8",
        // Pin the title and description to the top while the dialog body
        // scrolls. `pb-4` keeps the old gap below the title but paints it with
        // the header's own surface, so content cannot show through the gap;
        // the pseudo-element paints the dialog's top padding above it.
        sticky
          ? "bg-surface before:bg-surface sticky top-0 z-10 pb-4 before:absolute before:inset-x-0 before:-top-4 before:h-4 before:content-[''] sm:before:-top-6 sm:before:h-6"
          : "mb-4",
        className,
      )}
      {...props}
    />
  );
}

export function DialogFooter({
  className,
  sticky = true,
  ...props
}: React.ComponentProps<"div"> & { sticky?: boolean }) {
  return (
    <div
      className={cn(
        "flex flex-wrap justify-end gap-2",
        // The same treatment at the other end. `pt-5` replaces the old `mt-5`
        // so the footer's surface starts where the content stops, and the
        // pseudo-element paints the dialog's bottom padding so nothing scrolls
        // past the buttons.
        sticky
          ? "bg-surface after:bg-surface sticky bottom-0 z-10 pt-5 after:absolute after:inset-x-0 after:-bottom-4 after:h-4 after:content-[''] sm:after:-bottom-6 sm:after:h-6"
          : "mt-5",
        className,
      )}
      {...props}
    />
  );
}

export function DialogTitle({
  className,
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Title>) {
  return (
    <DialogPrimitive.Title
      className={cn("text-foreground text-[15px] font-semibold tracking-tight", className)}
      {...props}
    />
  );
}

export function DialogDescription({
  className,
  ...props
}: React.ComponentProps<typeof DialogPrimitive.Description>) {
  return (
    <DialogPrimitive.Description
      className={cn("text-muted-foreground text-[13px]", className)}
      {...props}
    />
  );
}
