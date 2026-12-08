import { createContext, useContext } from "react";

/**
 * Whether the workspace panel an application is running in is currently drawn.
 *
 * Hiding a panel does not unmount it — a live terminal, a log stream and a
 * half-filled form all have to survive a switch — so every polling query inside
 * it kept firing at a screen nobody was looking at. With several modules open
 * and most of them behind the active one, that is a steady stream of requests,
 * each one executed by a Cluster's Agent, producing data that is thrown away
 * before it is ever painted.
 *
 * React Query already stops polling a background *tab*; this is the same idea one
 * level down, for a workspace where a panel can be as hidden as a tab is.
 *
 * It reports drawn-ness, not focus. A visible panel cannot sit beside another
 * one, so the active module is the drawn one.
 *
 * Defaults to `true` so anything rendered outside a panel — sign-in, the shell
 * itself, a test — behaves exactly as it did before.
 */
export const WindowVisibilityContext = createContext(true);

export function useWindowVisible(): boolean {
  return useContext(WindowVisibilityContext);
}

/**
 * A React Query `refetchInterval` that pauses while the panel is hidden.
 *
 * `false` is how React Query is told to hold a poll without touching anything
 * else about the query: what is already cached stays cached and stays readable,
 * and showing the panel again starts the interval from that point.
 */
export function pollWhileVisible(visible: boolean, intervalMs: number): number | false {
  return visible ? intervalMs : false;
}
