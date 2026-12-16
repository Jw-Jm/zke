import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";

import { api, unwrap, unwrapRaw } from "../client";
import { queryKeys } from "../query-keys";
import type { AuditAction, AuditArchiveStatus, AuditEvent, PageParams, Pagination } from "../types";

export type AuditFilters = {
  actor_type?: "user" | "agent" | "system";
  result?: "succeeded" | "failed" | "denied";
  action?: string;
  target_type?: string;
  request_id?: string;
  tenant_id?: string;
  project_id?: string;
  cluster_id?: string;
};

export type AuditEventListResult = { audit_events: AuditEvent[]; pagination: Pagination };

/** Audit events have no free-text search; only these filters are accepted. */
type AuditListParams = PageParams & AuditFilters;

/**
 * Audit events page the same way as every other list: `limit`/`offset` with a
 * total for the whole filtered set. The Server scopes the result to what the
 * caller's `audit.read` bindings allow, so the total already reflects
 * visibility rather than the raw table size.
 */
export function useAuditEvents(params: AuditListParams = {}, enabled = true) {
  const query = Object.fromEntries(
    Object.entries(params).filter(([, value]) => value !== undefined && value !== ""),
  );

  return useQuery({
    queryKey: queryKeys.auditEvents(query),
    enabled,
    queryFn: async ({ signal }) =>
      unwrap(
        await api.GET("/api/v1/audit-events", { params: { query }, signal }),
      ) as AuditEventListResult,
    placeholderData: (previous) => previous,
  });
}

/**
 * The audit action vocabulary, so the Console can offer the exact values the
 * `action` filter matches on instead of asking an operator to type one.
 *
 * The list comes from the Server rather than a constant here: it is the Server
 * that writes these names, and a copy in the Console would be a second
 * definition with nothing keeping it in step. It is a closed set that only
 * changes when the Server does, so it is cached for the session.
 */
/**
 * Archive delivery and integrity state. System-wide, so the server requires a
 * global `audit.read`; a tenant-scoped auditor simply gets a 403 and the strip
 * stays hidden behind the error state.
 */
export function useAuditArchiveStatus(enabled = true) {
  return useQuery({
    queryKey: queryKeys.auditArchive(),
    enabled,
    queryFn: async ({ signal }) =>
      unwrap(await api.GET("/api/v1/audit-events/archive", { signal })) as {
        archive: AuditArchiveStatus;
      },
  });
}

/** Re-check the newest segments and record the verification as an audit event. */
export function useVerifyAuditArchive() {
  const queryClient = useQueryClient();
  return useMutation({
    mutationFn: async () => {
      const result = await api.POST("/api/v1/audit-events/archive/verify");
      return unwrap(result) as { archive: AuditArchiveStatus };
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: queryKeys.auditArchive() });
    },
  });
}

/**
 * Download a closed window of events as NDJSON. The response is not the JSON
 * envelope, so it is read with `parseAs: "text"` and handed to the browser as a
 * file; the manifest trailer carries the digest the recipient can check.
 */
export async function downloadAuditExport(
  filters: AuditFilters,
  from: string,
  to: string,
): Promise<void> {
  const query = Object.fromEntries(
    Object.entries({ ...filters, from, to, export_limit: 10000 }).filter(
      ([, value]) => value !== undefined && value !== "",
    ),
  );
  const result = await api.GET("/api/v1/audit-events/export", {
    params: { query },
    parseAs: "text",
  });
  const body = unwrapRaw<string>(result);
  const url = URL.createObjectURL(new Blob([body], { type: "application/x-ndjson" }));
  try {
    const anchor = document.createElement("a");
    anchor.href = url;
    anchor.download = `yce-audit-${from.replaceAll(":", "")}-${to.replaceAll(":", "")}.ndjson`;
    anchor.click();
  } finally {
    URL.revokeObjectURL(url);
  }
}

export function useAuditActions(enabled = true) {
  return useQuery({
    queryKey: queryKeys.auditActions(),
    enabled,
    staleTime: Infinity,
    queryFn: async ({ signal }) =>
      unwrap(await api.GET("/api/v1/audit-events/actions", { signal })) as {
        audit_actions: AuditAction[];
      },
  });
}
