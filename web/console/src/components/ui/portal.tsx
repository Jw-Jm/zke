import { createContext, useContext } from "react";

/**
 * Where transient overlays portal to.
 *
 * A module with an open dialog or menu must not leave it floating over another
 * module after a programmatic switch (an AIOps evidence link, a deep link). The
 * workspace gives each hidden panel its own host element and hides that host
 * with the panel, so a portalled overlay belongs to the module that opened it.
 * Outside the workspace the context is empty and overlays use `document.body`.
 */
export const PortalContainerContext = createContext<HTMLElement | null>(null);

export function usePortalContainer(): HTMLElement | undefined {
  return useContext(PortalContainerContext) ?? undefined;
}
