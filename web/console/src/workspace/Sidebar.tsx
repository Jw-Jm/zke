import * as DialogPrimitive from "@radix-ui/react-dialog";
import { X } from "lucide-react";

import type { AppManifest } from "@/apps/types";
import { Button } from "@/components/ui/button";
import { cn } from "@/lib/cn";

export type WorkspaceNavGroup = { label: string; items: AppManifest[] };

function NavItem({
  manifest,
  active,
  onSelect,
}: {
  manifest: AppManifest;
  active: boolean;
  onSelect: (appId: string) => void;
}) {
  const Icon = manifest.icon;
  return (
    <button
      type="button"
      aria-current={active ? "page" : undefined}
      onClick={() => onSelect(manifest.id)}
      className={cn(
        "zke-focus zke-control rounded-control relative flex w-full items-center gap-2.5 px-3 py-1.5 text-left text-[13px] transition-colors",
        active
          ? "bg-primary-surface text-foreground font-medium"
          : "text-muted-foreground hover:bg-surface hover:text-foreground",
      )}
    >
      {active ? (
        <span aria-hidden className="bg-primary absolute inset-y-1.5 left-0 w-0.5 rounded-full" />
      ) : null}
      <Icon
        className={cn("size-4 shrink-0", active ? "text-primary" : "text-subtle-foreground")}
        strokeWidth={1.75}
        aria-hidden
      />
      <span className="truncate">{manifest.title}</span>
    </button>
  );
}

function WorkspaceNav({
  groups,
  settings,
  activeAppId,
  onSelect,
}: {
  groups: WorkspaceNavGroup[];
  settings?: AppManifest;
  activeAppId: string | null;
  onSelect: (appId: string) => void;
}) {
  return (
    <div className="flex min-h-0 flex-1 flex-col">
      <nav aria-label="功能菜单" className="min-h-0 flex-1 overflow-y-auto px-2 py-3">
        {groups.map((group) => (
          <div key={group.label} className="mb-4 last:mb-0">
            <p className="text-subtle-foreground px-3 pb-1.5 text-[11px] font-medium">
              {group.label}
            </p>
            <ul className="grid gap-0.5">
              {group.items.map((manifest) => (
                <li key={manifest.id}>
                  <NavItem
                    manifest={manifest}
                    active={manifest.id === activeAppId}
                    onSelect={onSelect}
                  />
                </li>
              ))}
            </ul>
          </div>
        ))}
      </nav>

      {settings ? (
        <div className="border-border border-t p-2">
          <NavItem manifest={settings} active={settings.id === activeAppId} onSelect={onSelect} />
        </div>
      ) : null}
    </div>
  );
}

/** Fixed navigation column from 600px up; the drawer takes over below it. */
export function WorkspaceSidebar({
  groups,
  settings,
  activeAppId,
  onSelect,
}: {
  groups: WorkspaceNavGroup[];
  settings?: AppManifest;
  activeAppId: string | null;
  onSelect: (appId: string) => void;
}) {
  return (
    <aside className="border-border bg-surface-muted/60 hidden w-[216px] shrink-0 flex-col border-r min-[600px]:flex">
      <WorkspaceNav
        groups={groups}
        settings={settings}
        activeAppId={activeAppId}
        onSelect={onSelect}
      />
    </aside>
  );
}

/**
 * The narrow-viewport menu, as a modal drawer.
 *
 * Radix owns Escape and the focus trap; the trigger sits outside this Root, so
 * the shell returns focus itself when the drawer closes. The panel is full
 * height under the bar so a short landscape screen scrolls the list rather than
 * clipping 系统设置.
 */
export function WorkspaceDrawer({
  open,
  onOpenChange,
  groups,
  settings,
  activeAppId,
  onSelect,
}: {
  open: boolean;
  onOpenChange: (open: boolean) => void;
  groups: WorkspaceNavGroup[];
  settings?: AppManifest;
  activeAppId: string | null;
  onSelect: (appId: string) => void;
}) {
  return (
    <DialogPrimitive.Root open={open} onOpenChange={onOpenChange}>
      <DialogPrimitive.Portal>
        <DialogPrimitive.Overlay className="zke-overlay-motion fixed inset-0 z-1000 bg-black/35" />
        <DialogPrimitive.Content
          className={cn(
            "zke-dialog-motion border-border bg-surface shadow-window-focused fixed inset-y-0 left-0 z-1001 flex w-[min(17rem,85vw)] flex-col border-r",
          )}
        >
          <div className="border-border flex h-12 shrink-0 items-center justify-between border-b px-3">
            <DialogPrimitive.Title className="text-foreground text-sm font-semibold">
              功能菜单
            </DialogPrimitive.Title>
            <DialogPrimitive.Close asChild>
              <Button variant="ghost" size="icon-sm" aria-label="关闭功能菜单">
                <X />
              </Button>
            </DialogPrimitive.Close>
          </div>
          <DialogPrimitive.Description className="sr-only">
            选择要打开的模块。
          </DialogPrimitive.Description>
          <WorkspaceNav
            groups={groups}
            settings={settings}
            activeAppId={activeAppId}
            onSelect={onSelect}
          />
        </DialogPrimitive.Content>
      </DialogPrimitive.Portal>
    </DialogPrimitive.Root>
  );
}
