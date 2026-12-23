import { parseLogTime } from "./logFormat.ts";
import type { ActiveRequest, RequestLog } from "./types";
import { activeMatchesFilters as matchesActiveCoreFilters } from "./logFilter.ts";

export interface LogFilters {
  search?: string;
  clientType?: string;
  status?: string;
  upstreamId?: string;
  upstreamName?: string;
  tokenName?: string;
  model?: string;
  clientIP?: string;
  tokenId?: string;
  start?: string;
  end?: string;
  stream?: string;
  minDurationMs?: string;
}

/** List and SSE must receive exactly the same filters. */
export function logFilterQuery(filters: LogFilters): URLSearchParams {
  const query = new URLSearchParams();
  const names: Record<keyof LogFilters, string> = {
    search: "search",
    clientType: "client_type",
    status: "status",
    upstreamId: "upstream_id",
    upstreamName: "upstream_name",
    tokenName: "token_name",
    model: "model",
    clientIP: "client_ip",
    tokenId: "downstream_token_id",
    start: "start",
    end: "end",
    stream: "stream",
    minDurationMs: "min_duration_ms",
  };
  for (const [key, name] of Object.entries(names)) {
    const value = filters[key as keyof LogFilters]?.trim();
    if (value) query.set(name, value);
  }
  return query;
}

function containsTerm(term: string | undefined, ...values: (string | number | null | undefined)[]): boolean {
  const needle = term?.trim().toLowerCase();
  return !needle || values.some((value) => value != null && String(value).toLowerCase().includes(needle));
}

export function matchesLogFilters(log: RequestLog, filters: LogFilters): boolean {
  if (filters.upstreamId && String(log.upstream_id) !== filters.upstreamId) return false;
  if (filters.tokenId && String(log.downstream_token_id) !== filters.tokenId) return false;
  if (filters.clientType && log.client_type !== filters.clientType) return false;
  const status = log.status_code;
  if (filters.status === "none" && status != null) return false;
  if (filters.status === "error" && (status === 499 || (status != null && status >= 200 && status < 300))) return false;
  if (filters.status === "other" && !(status != null && ((status >= 100 && status < 200) || (status >= 300 && status < 400)))) return false;
  if (/^[245]xx$/.test(filters.status ?? "")) {
    const base = Number(filters.status![0]) * 100;
    if (status == null || status < base || status >= base + 100) return false;
  }
  if (filters.stream && Boolean(log.stream) !== (filters.stream === "true")) return false;
  if (filters.minDurationMs && (log.duration_ms == null || log.duration_ms < Number(filters.minDurationMs))) return false;
  const at = parseLogTime(log.created_at)?.getTime();
  if (filters.start && (at === undefined || at < Date.parse(filters.start))) return false;
  if (filters.end && (at === undefined || at >= Date.parse(filters.end))) return false;
  if (!containsTerm(filters.upstreamName, log.upstream_name)) return false;
  if (!containsTerm(filters.tokenName, log.downstream_token_name)) return false;
  if (!containsTerm(filters.clientIP, log.client_ip)) return false;
  if (!containsTerm(filters.model, log.model, log.request_model, log.upstream_model)) return false;
  return containsTerm(filters.search, log.id, log.model, log.request_model, log.upstream_model, log.upstream_name, log.downstream_token_name, log.client_ip, log.error, log.status_code);
}

/** Match only facts present in an in-flight snapshot, never a made-up log id. */
export function matchesActiveLogFilters(request: ActiveRequest, filters: LogFilters): boolean {
  if (!matchesActiveCoreFilters(request, { ...filters, search: "" })) return false;
  if (filters.tokenId && String(request.downstream_token_id ?? "") !== filters.tokenId) return false;
  // Active snapshots have no stream flag. An explicit transmission filter
  // cannot classify them yet, just as a final status filter cannot.
  if (filters.stream) return false;
  if (filters.minDurationMs && request.elapsed_ms < Number(filters.minDurationMs)) return false;
  const at = parseLogTime(request.started_at)?.getTime();
  if (filters.start && (at === undefined || at < Date.parse(filters.start))) return false;
  if (filters.end && (at === undefined || at >= Date.parse(filters.end))) return false;
  const needle = filters.search?.trim().toLowerCase();
  return !needle || [request.model, request.request_model, request.upstream_model,
    request.upstream_name, request.downstream_token_name, request.client_ip]
    .some((value) => value != null && String(value).toLowerCase().includes(needle));
}

const DRILLDOWN_KEY = "wildtoken_log_drilldown";
export function navigateToLogs(filters: LogFilters): void {
  try { sessionStorage.setItem(DRILLDOWN_KEY, JSON.stringify(filters)); } catch { /* In-memory event still works. */ }
  window.location.hash = "logs";
  window.dispatchEvent(new CustomEvent("console:log-filters", { detail: filters }));
}
export function saveLogDrilldown(filters: LogFilters): void {
  try {
    const cleaned = Object.fromEntries(
      Object.entries(filters).filter(([, v]) => typeof v === "string" && v.trim() !== "")
    );
    if (Object.keys(cleaned).length === 0) {
      sessionStorage.removeItem(DRILLDOWN_KEY);
    } else {
      sessionStorage.setItem(DRILLDOWN_KEY, JSON.stringify(cleaned));
    }
  } catch { /* Storage not accessible */ }
}
export function clearLogDrilldown(): void {
  try { sessionStorage.removeItem(DRILLDOWN_KEY); } catch { /* Storage not accessible */ }
}
export function readLogDrilldown(): LogFilters {
  try {
    const value: unknown = JSON.parse(sessionStorage.getItem(DRILLDOWN_KEY) ?? "{}");
    if (!value || typeof value !== "object") return {};
    return Object.fromEntries(Object.entries(value).filter(([, item]) => typeof item === "string"));
  } catch { return {}; }
}
