import { create } from "zustand";

import { findAppManifest, isCustomApplicationManifestId } from "@/apps/registry";
import { randomUuid } from "@/lib/uuid";

/**
 * One running application in the single workspace.
 *
 * The shell keeps every opened module mounted and shows one at a time. There is
 * no floating frame any more, so an instance carries only what the modules and
 * the navigation need: identity, the last title a caller supplied, and the
 * generation that remounts an application handed a new evidence target.
 */
export type WorkspaceInstance = {
  id: string;
  appId: string;
  title: string;
  /**
   * Bumped when an application must read its target again, because evidence and
   * deep links are consumed as the receiving application mounts.
   */
  generation: number;
};

export type OpenApplicationOptions = {
  title?: string;
  /** Restart an already-open application so it re-reads a new target. */
  restart?: boolean;
};

type WorkspaceState = {
  instances: Record<string, WorkspaceInstance>;
  order: string[];
  activeId: string | null;
  openApp: (appId: string, options?: OpenApplicationOptions) => string;
  activateApp: (instanceId: string) => void;
  closeApp: (instanceId: string) => void;
  setTitle: (instanceId: string, title: string) => void;
  closeAll: () => void;
};

/**
 * The workspace models one open instance per application.
 *
 * Background modules stay mounted so terminals, iframes, filters and drafts
 * survive a switch, exactly as they survived a minimized window before. Only
 * the active module is drawn and reports itself visible, which is what pauses
 * polling and keeps AIOps from taking the screen while the operator is
 * elsewhere.
 */
export const useWorkspaceStore = create<WorkspaceState>((set, get) => ({
  instances: {},
  order: [],
  activeId: null,

  openApp: (appId, options = {}) => {
    const manifest = findAppManifest(appId);
    if (!manifest && !isCustomApplicationManifestId(appId)) {
      throw new Error(`unknown application: ${appId}`);
    }

    const state = get();
    const existing = state.order.find((id) => state.instances[id]?.appId === appId);
    if (existing) {
      set((current) => {
        const instance = current.instances[existing];
        if (!instance) {
          return current;
        }
        return {
          instances: {
            ...current.instances,
            [existing]: {
              ...instance,
              title: options.title ?? instance.title,
              generation: options.restart ? instance.generation + 1 : instance.generation,
            },
          },
          activeId: existing,
        };
      });
      return existing;
    }

    const id = randomUuid();
    const instance: WorkspaceInstance = {
      id,
      appId,
      title: options.title ?? manifest?.title ?? "自定义应用",
      generation: 0,
    };
    set({
      instances: { ...state.instances, [id]: instance },
      order: [...state.order, id],
      activeId: id,
    });
    return id;
  },

  activateApp: (instanceId) =>
    set((state) => (state.instances[instanceId] ? { activeId: instanceId } : state)),

  closeApp: (instanceId) =>
    set((state) => {
      if (!state.instances[instanceId]) {
        return state;
      }
      const instances = { ...state.instances };
      delete instances[instanceId];
      const order = state.order.filter((id) => id !== instanceId);
      // Closing the active module falls back to the most recently opened one
      // rather than to an empty workspace.
      const activeId =
        state.activeId === instanceId
          ? (order[order.length - 1] ?? null)
          : (state.activeId ?? order[order.length - 1] ?? null);
      return { instances, order, activeId };
    }),

  setTitle: (instanceId, title) =>
    set((state) => {
      const instance = state.instances[instanceId];
      return instance
        ? { instances: { ...state.instances, [instanceId]: { ...instance, title } } }
        : state;
    }),

  closeAll: () => set({ instances: {}, order: [], activeId: null }),
}));

export function activeApplicationId(state: WorkspaceState): string | null {
  return state.activeId ? (state.instances[state.activeId]?.appId ?? null) : null;
}
