import { EMPTY_SCOPE, type ScopeSelection } from "@/api/types";

export type PersistedWorkspaceState = {
  version: 1;
  scope: ScopeSelection;
  /** The module the operator last worked in, and nothing about its layout. */
  activeAppId: string | null;
};

const STORAGE_PREFIX = "zke.workspace.layout.";
const LEGACY_STORAGE_PREFIX = "zke.desktop.layout.";

export function workspaceStorageKey(userId: string): string {
  return `${STORAGE_PREFIX}${userId}`;
}

function readIdentifier(value: unknown): string | null {
  return typeof value === "string" && value.length > 0 ? value : null;
}

function readName(value: unknown): string | null {
  return typeof value === "string" ? value : null;
}

/**
 * A stored scope is all-or-nothing: a Tenant without its Project (or the
 * reverse) is a half-pair no Server permission matches, so it is discarded
 * rather than hydrated and discovered by the first request.
 */
function parseScope(value: unknown): ScopeSelection {
  if (!value || typeof value !== "object") {
    return EMPTY_SCOPE;
  }
  const stored = value as Record<string, unknown>;
  const tenantId = readIdentifier(stored.tenantId);
  const projectId = readIdentifier(stored.projectId);
  if ((tenantId === null) !== (projectId === null)) {
    return EMPTY_SCOPE;
  }
  return {
    tenantId,
    tenantName: readName(stored.tenantName),
    projectId,
    projectName: readName(stored.projectName),
  };
}

/**
 * Workspace preference persistence.
 *
 * Only the scope identifiers and the last module are stored. Window geometry,
 * stacking and Dock visibility described the retired desktop and are not
 * imported; the old key is left untouched so a rollback still finds its layout.
 */
export function loadWorkspaceState(userId: string): PersistedWorkspaceState | null {
  try {
    const raw = localStorage.getItem(workspaceStorageKey(userId));
    if (!raw) {
      return null;
    }
    const parsed = JSON.parse(raw) as Partial<PersistedWorkspaceState>;
    if (parsed.version !== 1) {
      return null;
    }
    return {
      version: 1,
      scope: parseScope(parsed.scope),
      activeAppId: typeof parsed.activeAppId === "string" ? parsed.activeAppId : null,
    };
  } catch {
    return null;
  }
}

/**
 * First run on the new shell: take the scope and focused application from the
 * old desktop record, but none of its geometry.
 */
export function loadLegacyWorkspaceState(userId: string): PersistedWorkspaceState | null {
  try {
    const raw = localStorage.getItem(`${LEGACY_STORAGE_PREFIX}${userId}`);
    if (!raw) {
      return null;
    }
    const parsed = JSON.parse(raw) as {
      desktop?: {
        version?: number;
        focusedId?: string | null;
        windows?: Array<{ id?: string; appId?: string }>;
      };
      scope?: unknown;
    };
    if (!parsed.desktop || parsed.desktop.version !== 1 || !Array.isArray(parsed.desktop.windows)) {
      return null;
    }
    const focused = parsed.desktop.windows.find(
      (window) => window.id && window.id === parsed.desktop?.focusedId,
    );
    return {
      version: 1,
      scope: parseScope(parsed.scope),
      activeAppId: focused?.appId ?? null,
    };
  } catch {
    return null;
  }
}

export function saveWorkspaceState(userId: string, state: PersistedWorkspaceState): void {
  try {
    localStorage.setItem(workspaceStorageKey(userId), JSON.stringify(state));
  } catch {
    // Storage may be unavailable or full; the workspace keeps working in memory.
  }
}

/**
 * Writes an explicit empty preference instead of deleting the key.
 *
 * Leaving no record would make the next load import the old desktop layout
 * again, undoing the reset.
 */
export function resetWorkspaceState(userId: string): void {
  saveWorkspaceState(userId, { version: 1, scope: EMPTY_SCOPE, activeAppId: null });
}
