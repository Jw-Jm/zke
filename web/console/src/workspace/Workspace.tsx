import { memo, Suspense, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { createPortal } from "react-dom";
import { useQueryClient } from "@tanstack/react-query";
import { ExternalLink } from "lucide-react";

import { useClusterEvents } from "@/api/events";
import { useCustomApplications } from "@/api/queries/custom-applications";
import { projectListQueryOptions, tenantListQueryOptions } from "@/api/queries/resources";
import { EMPTY_SCOPE, type Permission } from "@/api/types";
import { stashEvidenceTarget } from "@/apps/evidence-link";
import {
  APP_MANIFESTS,
  createCustomApplicationManifest,
  customApplicationProjectId,
  findAppManifest,
  isCustomApplicationManifestId,
} from "@/apps/registry";
import type { AppManifest } from "@/apps/types";
import { useSessionContext } from "@/auth/session-context";
import { AppErrorBoundary } from "@/components/common/error-boundary";
import { EmptyState, LoadingState } from "@/components/common/state";
import { Button } from "@/components/ui/button";
import { PortalContainerContext } from "@/components/ui/portal";
import { WindowVisibilityContext } from "@/desktop/window-visibility";
import { cn } from "@/lib/cn";
import { useScopeStore } from "@/scope/scope-store";

import { TopBar } from "../desktop/TopBar";
import {
  loadLegacyWorkspaceState,
  loadWorkspaceState,
  resetWorkspaceState,
  saveWorkspaceState,
} from "./persistence";
import { WorkspaceDrawer, WorkspaceSidebar } from "./Sidebar";
import { useWorkspaceStore, type WorkspaceInstance } from "./workspace-store";

const PERSIST_DEBOUNCE_MS = 400;

const NAV_GROUPS: Array<{ label: string; ids: string[] }> = [
  {
    label: "集群与应用",
    ids: ["cluster-access", "container-service", "helm", "custom-applications"],
  },
  { label: "运维工具", ids: ["monitoring", "terminal", "aiops"] },
  { label: "平台管理", ids: ["resources", "access-audit", "platform"] },
];

function applicationVisible(
  manifest: AppManifest,
  context: {
    aiopsEnabled: boolean;
    isGlobalAdmin: boolean;
    canAnywhere: (permission: Permission) => boolean;
    canReadSelectedProject: boolean;
  },
): boolean {
  if (manifest.requiresGlobalAdmin && !context.isGlobalAdmin) {
    return false;
  }
  if (manifest.requiresPlatformFeature === "aiops" && !context.aiopsEnabled) {
    return false;
  }
  // Project applications are only meaningful with the active Project's read
  // permission; `canAnywhere` would offer a Project entry the Server then
  // refuses for this scope.
  if (manifest.id === "custom-applications") {
    return context.canReadSelectedProject;
  }
  if (manifest.availability.state === "planned" || manifest.requiredPermissions.length === 0) {
    return true;
  }
  return manifest.requiredPermissions.some((permission) => context.canAnywhere(permission));
}

/**
 * The authenticated shell.
 *
 * A fixed global bar, a grouped navigation column and one work area. Opened
 * modules stay mounted and are hidden when inactive, so a terminal, an iframe,
 * a filter or a draft survives a switch exactly as it survived a minimized
 * window. Nothing floats: there is one visible module at a time, chosen by the
 * navigation, a deep link or an evidence reference.
 */
export function Workspace() {
  const queryClient = useQueryClient();
  const { session, permissions } = useSessionContext();
  const userId = session?.user.id ?? null;
  const clusterEventsAllowed = Boolean(session) && permissions.canAnywhere("cluster.read");
  const { state: streamState, lastEventAt } = useClusterEvents(clusterEventsAllowed);

  const instances = useWorkspaceStore((state) => state.instances);
  const order = useWorkspaceStore((state) => state.order);
  const activeId = useWorkspaceStore((state) => state.activeId);
  const openApp = useWorkspaceStore((state) => state.openApp);
  const closeApp = useWorkspaceStore((state) => state.closeApp);
  const setTitle = useWorkspaceStore((state) => state.setTitle);
  const closeAll = useWorkspaceStore((state) => state.closeAll);

  const globalScope = useScopeStore((state) => state.scope);
  const setScope = useScopeStore((state) => state.setScope);
  const hydrateScope = useScopeStore((state) => state.hydrate);
  const resetScope = useScopeStore((state) => state.reset);

  const canReadSelectedProject = permissions.can("project.read", {
    type: "project",
    tenantId: globalScope.tenantId,
    projectId: globalScope.projectId,
  });
  const customApplicationsQuery = useCustomApplications(
    globalScope.projectId,
    canReadSelectedProject,
  );
  const customManifests = useMemo(
    () => (customApplicationsQuery.data?.applications ?? []).map(createCustomApplicationManifest),
    [customApplicationsQuery.data?.applications],
  );

  const isVisible = useCallback(
    (manifest: AppManifest) =>
      applicationVisible(manifest, {
        aiopsEnabled: Boolean(session?.features.aiops),
        isGlobalAdmin: permissions.isGlobalAdmin,
        canAnywhere: (permission) => permissions.canAnywhere(permission),
        canReadSelectedProject,
      }),
    [canReadSelectedProject, permissions, session?.features.aiops],
  );

  const visibleManifests = useMemo(
    () => APP_MANIFESTS.filter((manifest) => isVisible(manifest)),
    [isVisible],
  );
  const visibleById = useMemo(
    () => new Map(visibleManifests.map((manifest) => [manifest.id, manifest])),
    [visibleManifests],
  );
  const menus = useMemo(
    () =>
      NAV_GROUPS.map((group) => ({
        label: group.label,
        items: group.ids
          .map((id) => visibleById.get(id))
          .filter((manifest): manifest is AppManifest => Boolean(manifest)),
      })).filter((group) => group.items.length > 0),
    [visibleById],
  );
  const settings = visibleById.get("settings");
  const defaultAppId = useMemo(
    () =>
      visibleById.get("container-service")?.id ?? menus[0]?.items[0]?.id ?? settings?.id ?? null,
    [menus, settings, visibleById],
  );

  const manifests = useMemo(
    () =>
      new Map([...APP_MANIFESTS, ...customManifests].map((manifest) => [manifest.id, manifest])),
    [customManifests],
  );

  const [drawerOpen, setDrawerOpen] = useState(false);
  const menuButtonRef = useRef<HTMLButtonElement>(null);
  const workspaceRef = useRef<HTMLElement>(null);
  // Panels are not drawn until the current account's preference has been
  // loaded. Without this gate a second operator in the same browser could see
  // the previous account's terminal or iframe for the frame before hydration
  // clears the in-memory instances.
  const [hydratedUserId, setHydratedUserId] = useState<string | null>(null);
  const hydratedFor = useRef<string | null>(null);
  // A hydration can restart for the same account (logout, then login again) and
  // its default-Project request must not then write into the second session.
  const hydrationSequence = useRef(0);
  const currentUserId = useRef<string | null>(null);
  const mounted = useRef(true);
  const pendingCustomAppId = useRef<string | null>(null);
  const interacted = useRef(false);
  const persistTimer = useRef<ReturnType<typeof setTimeout> | null>(null);

  useEffect(() => {
    currentUserId.current = userId;
  }, [userId]);

  useEffect(
    () => () => {
      mounted.current = false;
    },
    [],
  );

  const openApplication = useCallback(
    (appId: string) => {
      interacted.current = true;
      pendingCustomAppId.current = null;
      openApp(appId);
    },
    [openApp],
  );

  // The menu button lives outside the Radix Dialog Root, so Radix has no
  // trigger to restore. Return focus after the drawer has unmounted: Escape and
  // the overlay go back to the button, choosing a module moves it to the work
  // area rather than to a button the drawer just hid.
  const closeDrawer = useCallback((focusTarget: "trigger" | "workspace") => {
    setDrawerOpen(false);
    requestAnimationFrame(() => {
      if (focusTarget === "workspace") {
        workspaceRef.current?.focus();
      } else {
        menuButtonRef.current?.focus();
      }
    });
  }, []);

  const handleDrawerOpenChange = useCallback(
    (open: boolean) => {
      if (open) {
        setDrawerOpen(true);
        return;
      }
      closeDrawer("trigger");
    },
    [closeDrawer],
  );

  const handleSelect = useCallback(
    (appId: string) => {
      openApplication(appId);
      if (drawerOpen) {
        closeDrawer("workspace");
      }
    },
    [closeDrawer, drawerOpen, openApplication],
  );

  // The drawer trigger only exists below the breakpoint. Once the window is
  // wide enough for the fixed column, leaving the drawer open would cover the
  // work area with no visible button to close it.
  useEffect(() => {
    if (!drawerOpen) {
      return;
    }
    const wide = window.matchMedia("(min-width: 600px)");
    const closeAtBreakpoint = () => {
      if (wide.matches) {
        setDrawerOpen(false);
      }
    };
    closeAtBreakpoint();
    wide.addEventListener("change", closeAtBreakpoint);
    return () => wide.removeEventListener("change", closeAtBreakpoint);
  }, [drawerOpen]);

  const handleOpenApp = useCallback(
    (appId: string, options?: { title?: string }) => {
      interacted.current = true;
      pendingCustomAppId.current = null;
      openApp(appId, options);
    },
    [openApp],
  );

  const activeInstance = activeId ? instances[activeId] : undefined;
  const activeAppId = activeInstance?.appId ?? null;
  // A custom application is opened from 应用中心; the parent entry stays
  // selected so the operator can click it again to return to the list.
  const navActiveId =
    activeAppId && isCustomApplicationManifestId(activeAppId) ? "custom-applications" : activeAppId;

  /*
   * Restore the saved scope and module, honour a deep link, then resolve the
   * login default. The deep link wins over the saved module, and a target that
   * no longer passes the same visibility check falls back instead of opening an
   * application the identity cannot use.
   */
  useEffect(() => {
    if (!userId || hydratedFor.current === userId) {
      return;
    }
    hydratedFor.current = userId;
    const hydration = ++hydrationSequence.current;
    const hydrationStillCurrent = () =>
      mounted.current &&
      hydrationSequence.current === hydration &&
      currentUserId.current === userId &&
      hydratedFor.current === userId;
    closeAll();
    interacted.current = false;
    pendingCustomAppId.current = null;

    const stored = loadWorkspaceState(userId) ?? loadLegacyWorkspaceState(userId);

    const params = new URLSearchParams(window.location.search);
    const appId = params.get("app");
    const tenantId = params.get("tenant");
    const projectId = params.get("project");
    const clusterId = params.get("cluster");
    const namespace = params.get("namespace");
    const evidenceKind = params.get("evidence_kind");
    const gvk = params.get("gvk");
    const resource = params.get("resource");
    const query = params.get("query");

    const requestedScope =
      tenantId && projectId ? { tenantId, tenantName: null, projectId, projectName: null } : null;
    // An explicit Project replaces the saved one instead of letting the old
    // scope's module or application list warm up first.
    if (requestedScope) {
      setScope(requestedScope);
    } else if (stored) {
      hydrateScope(stored.scope);
    } else {
      resetScope();
    }

    const targetScope = requestedScope ?? stored?.scope ?? EMPTY_SCOPE;
    const sameScopeAsStored = Boolean(
      stored &&
      stored.scope.tenantId === targetScope.tenantId &&
      stored.scope.projectId === targetScope.projectId,
    );
    const canReadTargetProject = Boolean(
      targetScope.tenantId &&
      targetScope.projectId &&
      permissions.can("project.read", {
        type: "project",
        tenantId: targetScope.tenantId,
        projectId: targetScope.projectId,
      }),
    );
    const targetVisible = (manifest: AppManifest) =>
      applicationVisible(manifest, {
        aiopsEnabled: Boolean(session?.features.aiops),
        isGlobalAdmin: permissions.isGlobalAdmin,
        canAnywhere: (permission) => permissions.canAnywhere(permission),
        canReadSelectedProject: canReadTargetProject,
      });
    const explicitCustomId = appId && isCustomApplicationManifestId(appId) ? appId : null;
    const explicitStaticManifest = appId && !explicitCustomId ? findAppManifest(appId) : undefined;
    const explicitStaticId =
      explicitStaticManifest && targetVisible(explicitStaticManifest)
        ? explicitStaticManifest.id
        : null;
    if (explicitStaticId && tenantId && projectId && clusterId) {
      stashEvidenceTarget({
        appId: explicitStaticId,
        projectId,
        clusterId,
        namespace,
        evidenceKind,
        gvk,
        resource,
        query,
      });
    }

    let targetAppId: string | null;
    if (appId) {
      // An explicit module is the only candidate. If it is gone or no longer
      // permitted, the default entry takes over — never the module another
      // Project was left on.
      targetAppId = explicitStaticId ?? defaultAppId;
      // A custom endpoint needs the selected Project's application list, which
      // arrives asynchronously. Opening it here would restore a stale or
      // unknown frame before the Server has said the entry exists. The pending
      // effect also confirms that the selected Project is the one named in the
      // id, including after a default Project resolves.
      if (explicitCustomId) {
        pendingCustomAppId.current = explicitCustomId;
      }
    } else if (sameScopeAsStored && stored?.activeAppId) {
      const storedAppId = stored.activeAppId;
      if (isCustomApplicationManifestId(storedAppId)) {
        if (
          canReadTargetProject &&
          customApplicationProjectId(storedAppId) === targetScope.projectId
        ) {
          pendingCustomAppId.current = storedAppId;
        }
        targetAppId = defaultAppId;
      } else {
        const storedManifest = findAppManifest(storedAppId);
        targetAppId =
          storedManifest && targetVisible(storedManifest) ? storedManifest.id : defaultAppId;
      }
    } else {
      targetAppId = defaultAppId;
    }

    if (targetAppId) {
      openApp(targetAppId);
    }

    // No saved or explicitly linked Project: resolve the first active
    // Tenant/Project once, and only if this hydration still owns the account.
    if (!requestedScope && !stored?.scope.projectId) {
      void (async () => {
        try {
          const tenants = await queryClient.fetchQuery(
            tenantListQueryOptions({ limit: 1, offset: 0, status: "active" }),
          );
          if (!hydrationStillCurrent()) {
            return;
          }
          const tenant = tenants.tenants[0];
          if (!tenant) {
            return;
          }
          const projects = await queryClient.fetchQuery(
            projectListQueryOptions(tenant.id, { limit: 1, offset: 0, status: "active" }),
          );
          if (!hydrationStillCurrent()) {
            return;
          }
          const project = projects.projects[0];
          if (!project || useScopeStore.getState().scope.projectId) {
            return;
          }
          setScope({
            tenantId: tenant.id,
            tenantName: tenant.name,
            projectId: project.id,
            projectName: project.name,
          });
        } catch {
          // The shell and its picker stay usable when default resolution fails.
        }
      })();
    }

    if (appId || (tenantId && projectId)) {
      window.history.replaceState(null, "", window.location.pathname);
    }
    setHydratedUserId(userId);
  }, [
    closeAll,
    defaultAppId,
    hydrateScope,
    openApp,
    permissions,
    queryClient,
    resetScope,
    session?.features.aiops,
    setScope,
    userId,
  ]);

  // Save the small preference the new shell owns: scope plus last module.
  useEffect(() => {
    if (!userId || hydratedFor.current !== userId) {
      return;
    }
    if (persistTimer.current) {
      clearTimeout(persistTimer.current);
    }
    persistTimer.current = setTimeout(() => {
      saveWorkspaceState(userId, {
        version: 1,
        scope: globalScope,
        activeAppId,
      });
    }, PERSIST_DEBOUNCE_MS);
    return () => {
      if (persistTimer.current) {
        clearTimeout(persistTimer.current);
      }
    };
  }, [activeAppId, globalScope, userId]);

  // A custom application belongs to the selected Project. Switching Project,
  // losing project.read or deleting the entry must unmount its external frame.
  useEffect(() => {
    const available = new Set(customManifests.map((manifest) => manifest.id));
    for (const instance of Object.values(instances)) {
      const projectId = customApplicationProjectId(instance.appId);
      if (!projectId) {
        continue;
      }
      if (
        projectId !== globalScope.projectId ||
        !canReadSelectedProject ||
        (customApplicationsQuery.data && !available.has(instance.appId))
      ) {
        closeApp(instance.id);
        continue;
      }
      const manifest = manifests.get(instance.appId);
      if (manifest && instance.title !== manifest.title) {
        setTitle(instance.id, manifest.title);
      }
    }
  }, [
    canReadSelectedProject,
    closeApp,
    customApplicationsQuery.data,
    customManifests,
    globalScope.projectId,
    instances,
    manifests,
    setTitle,
  ]);

  // A custom application target is known only after the selected Project's
  // list arrives. Open it only if it belongs to that same readable Project, the
  // entry still exists, and the operator has not chosen something else since.
  useEffect(() => {
    const pending = pendingCustomAppId.current;
    if (!pending || interacted.current || hydratedUserId !== userId) {
      return;
    }
    if (!globalScope.projectId) {
      // A link without an explicit or saved Project waits for the login default
      // to be resolved; only then can its Project be compared.
      return;
    }
    if (!canReadSelectedProject || customApplicationProjectId(pending) !== globalScope.projectId) {
      pendingCustomAppId.current = null;
      return;
    }
    if (customApplicationsQuery.data) {
      pendingCustomAppId.current = null;
      if (customManifests.some((manifest) => manifest.id === pending)) {
        openApp(pending);
      }
      return;
    }
    if (customApplicationsQuery.isError) {
      pendingCustomAppId.current = null;
    }
  }, [
    canReadSelectedProject,
    customApplicationsQuery.data,
    customApplicationsQuery.isError,
    customManifests,
    globalScope.projectId,
    hydratedUserId,
    openApp,
    userId,
  ]);

  // Permissions and the AIOps platform switch can change under an open module.
  // Close entries that are no longer visible, and if the active one went away,
  // land on the first module that is still available.
  useEffect(() => {
    for (const instance of Object.values(instances)) {
      if (isCustomApplicationManifestId(instance.appId)) {
        continue;
      }
      if (!visibleById.has(instance.appId)) {
        closeApp(instance.id);
      }
    }
    if (activeInstanceIsUnavailable(activeId, instances, visibleById) && defaultAppId) {
      openApp(defaultAppId);
    }
  }, [activeId, closeApp, defaultAppId, instances, openApp, visibleById]);

  const handleResetWorkspace = useCallback(() => {
    pendingCustomAppId.current = null;
    interacted.current = true;
    closeAll();
    resetScope();
    if (userId) {
      resetWorkspaceState(userId);
    }
    if (defaultAppId) {
      openApp(defaultAppId);
    }
  }, [closeAll, defaultAppId, openApp, resetScope, userId]);

  const openInstances = order
    .map((id) => instances[id])
    .filter((instance): instance is WorkspaceInstance => Boolean(instance));
  const projectKey = `${globalScope.tenantId ?? ""}:${globalScope.projectId ?? ""}`;
  const hydrated = hydratedUserId === userId;

  return (
    <div className="bg-surface-muted flex h-full min-h-0 flex-col">
      <TopBar
        streamState={streamState}
        lastEventAt={lastEventAt}
        menuOpen={drawerOpen}
        menuButtonRef={menuButtonRef}
        onOpenMenu={() => handleDrawerOpenChange(true)}
        onOpenApp={openApplication}
        onResetWorkspace={handleResetWorkspace}
      />

      <div className="flex min-h-0 flex-1">
        <WorkspaceSidebar
          groups={menus}
          settings={settings}
          activeAppId={navActiveId}
          onSelect={handleSelect}
        />

        <WorkspaceDrawer
          open={drawerOpen}
          onOpenChange={handleDrawerOpenChange}
          groups={menus}
          settings={settings}
          activeAppId={navActiveId}
          onSelect={handleSelect}
        />

        <main
          ref={workspaceRef}
          tabIndex={-1}
          aria-label="工作区"
          className="bg-surface @container relative min-h-0 min-w-0 flex-1 overflow-hidden focus:outline-none"
        >
          {!hydrated ? <LoadingState label="准备工作区…" /> : null}

          {hydrated && openInstances.length === 0 ? (
            <EmptyState
              className="h-full"
              title="没有可用的应用"
              description="当前身份在这个项目中还没有可打开的功能入口。"
            />
          ) : null}

          {hydrated
            ? openInstances.map((instance) => {
                const manifest = manifests.get(instance.appId);
                if (!manifest) {
                  return null;
                }
                return (
                  <WorkspacePanel
                    key={instance.id}
                    instance={instance}
                    manifest={manifest}
                    active={instance.id === activeId}
                    projectKey={projectKey}
                    openApp={handleOpenApp}
                  />
                );
              })
            : null}
        </main>
      </div>
    </div>
  );
}

function activeInstanceIsUnavailable(
  activeId: string | null,
  instances: Record<string, WorkspaceInstance>,
  visibleById: ReadonlyMap<string, AppManifest>,
): boolean {
  if (!activeId) {
    return false;
  }
  const instance = instances[activeId];
  if (!instance) {
    return true;
  }
  return !isCustomApplicationManifestId(instance.appId) && !visibleById.has(instance.appId);
}

const WorkspacePanel = memo(function WorkspacePanel({
  instance,
  manifest,
  active,
  projectKey,
  openApp,
}: {
  instance: WorkspaceInstance;
  manifest: AppManifest;
  active: boolean;
  projectKey: string;
  openApp: (appId: string, options?: { title?: string }) => void;
}) {
  /*
   * Overlays in a module portal to a host that is hidden with the module.
   * Portalling to `document.body` would leave an open dialog or menu floating
   * over whichever module replaced it. The host lives on `document.body` so a
   * fixed overlay is still positioned against the viewport rather than clipped
   * by the panel's container query.
   */
  const [portalHost, setPortalHost] = useState<HTMLDivElement | null>(null);
  const wasActive = useRef(active);
  // A dialog or menu opened in this module must not keep a focus trap when the
  // module goes behind another one. Only a real active-to-inactive switch is
  // touched: a panel that starts hidden has no layer of its own, and a blind
  // Escape on mount would close whichever overlay another module owns.
  useEffect(() => {
    const was = wasActive.current;
    wasActive.current = active;
    if (!was || active || !portalHost) {
      return;
    }
    const overlay = portalHost.querySelector(
      '[role="dialog"][data-state="open"], [role="alertdialog"][data-state="open"], [role="menu"][data-state="open"], [role="listbox"][data-state="open"]',
    );
    if (!overlay) {
      return;
    }
    overlay.dispatchEvent(
      new KeyboardEvent("keydown", { key: "Escape", bubbles: true, cancelable: true }),
    );
  }, [active, portalHost]);

  return (
    <>
      {createPortal(<div ref={setPortalHost} hidden={!active} inert={!active} />, document.body)}
      <section
        data-app-id={instance.appId}
        aria-hidden={!active}
        className={cn(
          "bg-surface absolute inset-0 min-h-0 flex-col overflow-hidden",
          active ? "flex" : "hidden",
        )}
      >
        {manifest.customApplication ? <CustomApplicationHeader manifest={manifest} /> : null}
        {/*
         * The shell is the container for applications that do not go through
         * AppShell (AIOps); AppShell declares its own nested containers below.
         */}
        <div className="@container min-h-0 flex-1 overflow-hidden">
          <PortalContainerContext.Provider value={portalHost}>
            <WindowVisibilityContext.Provider value={active}>
              <AppErrorBoundary key={`${instance.generation}:${projectKey}`} label={manifest.title}>
                <Suspense fallback={<LoadingState label="正在加载应用…" />}>
                  <manifest.entry windowId={instance.id} manifest={manifest} openApp={openApp} />
                </Suspense>
              </AppErrorBoundary>
            </WindowVisibilityContext.Provider>
          </PortalContainerContext.Provider>
        </div>
      </section>
    </>
  );
});

/**
 * The one piece of chrome the retired window frame carried that still belongs
 * here: a custom application opens in a sandboxed iframe, so the escape hatch
 * to its real origin stays at the top of its work area.
 */
function CustomApplicationHeader({ manifest }: { manifest: AppManifest }) {
  const application = manifest.customApplication;
  if (!application) {
    return null;
  }
  let host = application.url;
  try {
    host = new URL(application.url).host;
  } catch {
    // The Server validates the URL; a malformed stored value still renders.
  }
  return (
    <div className="border-border bg-surface flex h-10 shrink-0 items-center gap-2 border-b px-3">
      <div className="min-w-0">
        <p className="text-foreground truncate text-[13px] font-medium">{application.name}</p>
        <p className="text-subtle-foreground truncate text-[11px]">{host}</p>
      </div>
      <Button asChild size="sm" variant="secondary" className="ml-auto shrink-0">
        <a href={application.url} target="_blank" rel="noreferrer">
          <ExternalLink aria-hidden />
          新标签页打开
        </a>
      </Button>
    </div>
  );
}
