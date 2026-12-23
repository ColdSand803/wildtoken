import { useCallback, useEffect, useMemo, useRef, useState } from "react";

import { listLogClientTypes, listLogOptions, listLogs } from "./api";
import { clientTypeOptions } from "./clientTypes";
import { LatestRequest } from "./driver/latestRequest";
import { EMPTY_LOG_INPUTS, logOptions } from "./logFilter";
import type { LogInputs, LogOptions } from "./logFilter";
import {
  clearLogDrilldown,
  logFilterQuery,
  matchesActiveLogFilters as activeMatchesFilters,
  matchesLogFilters as logMatchesFilters,
  readLogDrilldown,
  saveLogDrilldown,
} from "./logFilters";
import type { LogFilters } from "./logFilters";
import { appendLogCursor, mergeLogRows, needsLogResync } from "./logQuery";
import type { LogCursor } from "./logQuery";
import type { RequestLogPage } from "./types";
import { useFailure } from "./useFailure";
import { useLogStream } from "./useLogStream";

function inputsFromFilters(filters: LogFilters): LogInputs {
  return {
    ...EMPTY_LOG_INPUTS,
    search: filters.search ?? "",
    upstreamId: filters.upstreamId ?? "",
    upstreamName: filters.upstreamName ?? "",
    tokenName: filters.tokenName ?? "",
    model: filters.model ?? "",
    clientIP: filters.clientIP ?? "",
  };
}

export function useLogQuery(onUnauthorized: (message: string) => void) {
  const [initial] = useState(readLogDrilldown);
  const [advanced, setAdvanced] = useState<LogFilters>(() => ({
    start: initial.start,
    end: initial.end,
    tokenId: initial.tokenId,
    stream: initial.stream,
    minDurationMs: initial.minDurationMs,
  }));
  const [rangeStart, setRangeStart] = useState("");
  const [rangeEnd, setRangeEnd] = useState("");
  const [live, setLive] = useState(true);
  const [page, setPage] = useState<RequestLogPage | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const [clientFilter, setClientFilter] = useState(initial.clientType ?? "");
  const [statusFilter, setStatusFilter] = useState(initial.status ?? "");
  const [inputs, setInputs] = useState<LogInputs>(() => inputsFromFilters(initial));
  const [applied, setApplied] = useState<LogInputs>(() => inputsFromFilters(initial));
  const [clientTypes, setClientTypes] = useState<string[]>([]);
  const [recent, setRecent] = useState<LogOptions | null>(null);
  const [pageSize, setPageSize] = useState(50);
  const [cursors, setCursors] = useState<LogCursor[]>([]);
  const [missedNew, setMissedNew] = useState(false);
  const [requests] = useState(() => new LatestRequest());
  const coveredThrough = useRef(0);
  const streamNewest = useRef(0);
  const seenNewestId = useRef(0);
  const onLatestPage = cursors.length === 0;
  const filters = useMemo<LogFilters>(() => ({
    ...advanced,
    ...applied,
    upstreamId: applied.upstreamId.replace(/^0+(?=\d)/, ""),
    clientType: clientFilter,
    status: statusFilter,
  }), [advanced, applied, clientFilter, statusFilter]);
  const filterQuery = logFilterQuery(filters).toString();
  const historical = Boolean(advanced.end && Date.parse(advanced.end) < Date.now() - 2000);
  const fail = useFailure(onUnauthorized);

  const load = useCallback(async (cursor?: LogCursor) => {
    const request = requests.start();
    const streamedBefore = streamNewest.current;
    setLoading(true);
    try {
      const loaded = await listLogs({
        ...filters,
        limit: pageSize,
        beforeCreatedAt: cursor?.created_at,
        beforeId: cursor?.id,
      }, request.signal);
      if (!request.current()) return;
      setPage(loaded);
      if (!cursor) coveredThrough.current = Math.max(streamedBefore, loaded.items[0]?.id ?? 0);
      setError("");
    } catch (error) {
      if (request.current()) fail(error, { into: setError });
    } finally {
      if (request.current()) setLoading(false);
    }
  }, [requests, fail, pageSize, filters]);

  useEffect(() => {
    void load(cursors.at(-1));
    return () => requests.invalidate();
  }, [load, cursors, requests]);

  const backToLatest = useCallback(() => {
    setCursors((current) => current.length === 0 ? current : []);
  }, []);

  function applyFilter(set: (value: string) => void, value: string) {
    set(value);
    backToLatest();
  }

  function changeInput(field: keyof LogInputs, value: string) {
    setInputs((current) => current[field] === value ? current : { ...current, [field]: value });
  }

  useEffect(() => {
    if (inputs === applied) return;
    const timer = setTimeout(() => { setApplied(inputs); backToLatest(); }, 400);
    return () => clearTimeout(timer);
  }, [inputs, applied, backToLatest]);

  useEffect(() => {
    const controller = new AbortController();
    listLogOptions(controller.signal).then(setRecent).catch(() => {});
    return () => controller.abort();
  }, []);

  useEffect(() => {
    saveLogDrilldown(filters);
  }, [filters]);

  useEffect(() => {
    const receive = (event: Event) => {
      const next = (event as CustomEvent<LogFilters>).detail;
      const nextInputs = inputsFromFilters(next);
      setAdvanced({
        start: next.start,
        end: next.end,
        tokenId: next.tokenId,
        stream: next.stream,
        minDurationMs: next.minDurationMs,
      });
      setInputs(nextInputs);
      setApplied(nextInputs);
      setClientFilter(next.clientType ?? "");
      setStatusFilter(next.status ?? "");
    };
    window.addEventListener("console:log-filters", receive);
    return () => window.removeEventListener("console:log-filters", receive);
  }, []);

  useEffect(() => {
    setCursors((current) => current.length ? [] : current);
    setPage(null);
  }, [filterQuery]);

  useEffect(() => {
    let current = true;
    listLogClientTypes().then((types) => { if (current) setClientTypes(types); }).catch(() => {});
    return () => { current = false; };
  }, []);

  const onResync = useCallback(() => {
    if (onLatestPage) void load();
    else setMissedNew(true);
  }, [load, onLatestPage]);
  const stream = useLogStream(live && !historical, onResync, filterQuery);

  useEffect(() => {
    if (onLatestPage) {
      for (const log of stream.logs) seenNewestId.current = Math.max(seenNewestId.current, log.id);
      setMissedNew(false);
    } else if (stream.logs.some((log) => log.id > seenNewestId.current && logMatchesFilters(log, filters))) {
      setMissedNew(true);
    }
  }, [stream.logs, onLatestPage, filters]);

  useEffect(() => {
    for (const log of stream.logs) streamNewest.current = Math.max(streamNewest.current, log.id);
  }, [stream.logs]);

  useEffect(() => {
    if (!needsLogResync(stream.evictedNewestId, coveredThrough.current, onLatestPage)) return;
    coveredThrough.current = stream.evictedNewestId;
    void load();
  }, [stream.evictedNewestId, onLatestPage, load]);

  const merged = useMemo(() => mergeLogRows(page?.items ?? [], stream.logs, onLatestPage, filters),
    [page?.items, stream.logs, onLatestPage, filters]);
  const logs = useMemo(() => merged.slice(0, pageSize), [merged, pageSize]);
  const hasMore = Boolean(page?.has_more) || merged.length > logs.length;
  const clientOptions = useMemo(() => clientTypeOptions(
    clientTypes, [...stream.logs, ...(page?.items ?? [])].map((log) => log.client_type), clientFilter,
  ), [clientTypes, stream.logs, page?.items, clientFilter]);

  const activeFromPage = page?.active ?? [];
  const activeLatest = stream.connected ? stream.active : activeFromPage;
  const options = useMemo(() => logOptions(recent, [...activeLatest, ...stream.logs, ...(page?.items ?? [])]),
    [recent, activeLatest, stream.logs, page?.items]);
  const active = onLatestPage
    ? activeLatest.filter((request) => activeMatchesFilters(request, filters))
    : [];
  const activeTotal = stream.connected ? stream.activeTotal : (page?.active_total ?? 0);

  function applyTimeRange() {
    const start = Date.parse(rangeStart);
    const end = Date.parse(rangeEnd);
    if (!Number.isFinite(start) || !Number.isFinite(end) || start >= end || end - start > 366 * 86400000) {
      setError("请选择完整起止时间，开始须早于结束，范围不超过 366 天。");
      return;
    }
    setAdvanced((value) => ({ ...value, start: new Date(start).toISOString(), end: new Date(end).toISOString() }));
    setError("");
  }

  function clearFilters() {
    clearLogDrilldown();
    setAdvanced({});
    setRangeStart("");
    setRangeEnd("");
    setInputs(EMPTY_LOG_INPUTS);
    setApplied(EMPTY_LOG_INPUTS);
    setStatusFilter("");
    setClientFilter("");
    setCursors([]);
    setError("");
  }

  function goLatest() { setCursors([]); setMissedNew(false); }
  return {
    logs, loading, error, active, activeLatest, activeTotal, clientOptions,
    connected: stream.connected, rpm: stream.rpm ?? page?.recent_rpm ?? null, tpm: stream.tpm ?? page?.recent_tpm ?? null,
    inputs, changeInput, options, clientFilter, statusFilter,
    advanced, setAdvanced, rangeStart, setRangeStart, rangeEnd, setRangeEnd,
    applyTimeRange, clearFilters, live, setLive, historical, filters,
    changeClient: (value: string) => applyFilter(setClientFilter, value),
    changeStatus: (value: string) => applyFilter(setStatusFilter, value),
    pageSize, pageNumber: cursors.length + 1, onLatestPage, hasMore, missedNew, goLatest,
    changePageSize: (value: number) => { setPageSize(value); setCursors([]); },
    previousPage: () => setCursors((stack) => stack.slice(0, -1)),
    nextPage: () => setCursors((stack) => appendLogCursor(stack, logs)),
    reload: () => load(cursors.at(-1)),
  };
}

export type LogQuery = ReturnType<typeof useLogQuery>;
