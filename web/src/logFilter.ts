/**
 * 日志页筛选在前端的复刻。
 *
 * 分页走服务端筛选，但流推来的新日志没经过查询，得在前端按同一套规则再判
 * 一次，否则筛着 5xx 时一条 200 结束了也会插进列表。规则照抄
 * internal/db/log.go 的 appendFilters，两边改一处要同步另一处。
 */

import type { ActiveRequest, RequestLog } from "./types";

type LogFilterRow = Pick<
  RequestLog,
  | "upstream_id"
  | "client_type"
  | "client_ip"
  | "model"
  | "request_model"
  | "upstream_model"
  | "upstream_name"
  | "downstream_token_name"
  | "status_code"
  | "error"
> & { id: number | null };

export const EMPTY_LOG_INPUTS = {
  search: "", upstreamId: "", upstreamName: "", tokenName: "", model: "", clientIP: "",
};

export type LogInputs = typeof EMPTY_LOG_INPUTS;
export type LogOptions = Record<Exclude<keyof LogInputs, "search" | "upstreamId">, string[]>;

type OptionRow = Pick<RequestLog, "upstream_name" | "downstream_token_name" | "model" | "request_model" | "upstream_model" | "client_ip">;

export function logOptions(recent: LogOptions | null, rows: OptionRow[]): LogOptions {
  function choices(field: keyof LogOptions, ...columns: (keyof OptionRow)[]) {
    const values = new Set<string>();
    for (const row of rows) {
      for (const column of columns) {
        const value = row[column]?.trim();
        if (value && value.length <= 200) values.add(value);
      }
    }
    for (const value of recent?.[field] ?? []) values.add(value);
    return [...values];
  }

  return {
    upstreamName: choices("upstreamName", "upstream_name"),
    tokenName: choices("tokenName", "downstream_token_name"),
    model: choices("model", "request_model", "upstream_model", "model"),
    clientIP: choices("clientIP", "client_ip"),
  };
}

export interface LogFilters extends Partial<LogInputs> {
  clientType?: string;
  /** "" | "2xx" | "4xx" | "5xx" | "other" | "none" | "error" */
  status?: string;
}

function matchesStatus(code: number | null, status: string): boolean {
  if (!status) return true;
  if (status === "none") return code === null;
  if (status === "error") return code === null || (code !== 499 && (code < 200 || code >= 300));
  if (status === "other") return code !== null && ((code >= 100 && code < 200) || (code >= 300 && code < 400));
  if (code === null) return false;

  const bucket = { "2xx": 200, "4xx": 400, "5xx": 500 }[status];
  // 不认识的档位服务端也不筛。
  if (bucket === undefined) return true;
  return code >= bucket && code < bucket + 100;
}

function contains(term: string | undefined, ...values: (string | number | null)[]): boolean {
  const needle = term?.trim().toLowerCase();
  return !needle || values.some((value) => value != null && String(value).toLowerCase().includes(needle));
}

export function logMatchesFilters(row: LogFilterRow, filters: LogFilters): boolean {
  if (filters.upstreamId && String(row.upstream_id ?? "") !== filters.upstreamId) return false;
  if (filters.clientType && row.client_type !== filters.clientType) return false;
  if (!matchesStatus(row.status_code, filters.status ?? "")) return false;
  if (!contains(filters.upstreamName, row.upstream_name)) return false;
  if (!contains(filters.tokenName, row.downstream_token_name)) return false;
  if (!contains(filters.clientIP, row.client_ip)) return false;
  if (!contains(filters.model, row.model, row.request_model, row.upstream_model)) return false;
  return contains(filters.search, row.model, row.request_model, row.upstream_model, row.upstream_name,
    row.downstream_token_name, row.client_ip, row.error, row.id, row.status_code);
}

export function activeMatchesFilters(row: ActiveRequest, filters: LogFilters): boolean {
  // 在途 ID 不是日志 ID；最终状态码、错误尚未落定，不匹配任何已完结状态档。
  if (filters.status && filters.status !== "none") return false;
  return logMatchesFilters({ ...row, id: null, status_code: null, error: null }, { ...filters, status: "" });
}
