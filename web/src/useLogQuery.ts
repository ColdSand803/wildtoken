import { useCallback, useEffect, useMemo, useRef, useState } from "react";

import { listLogClientTypes, listLogOptions, listLogs } from "./api";
import { clientTypeOptions } from "./clientTypes";
import { LatestRequest } from "./driver/latestRequest";
import { activeMatchesFilters, EMPTY_LOG_INPUTS, logMatchesFilters, logOptions } from "./logFilter";
import type { LogFilters, LogInputs, LogOptions } from "./logFilter";
import { appendLogCursor, mergeLogRows, needsLogResync } from "./logQuery";
import type { LogCursor } from "./logQuery";
import type { RequestLogPage } from "./types";
import { useFailure } from "./useFailure";
import { useLogStream } from "./useLogStream";

export function useLogQuery(onUnauthorized: (message: string) => void) {
  const [page, setPage] = useState<RequestLogPage | null>(null);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const [clientFilter, setClientFilter] = useState("");
  const [statusFilter, setStatusFilter] = useState("");
  const [inputs, setInputs] = useState(EMPTY_LOG_INPUTS);
  const [applied, setApplied] = useState(EMPTY_LOG_INPUTS);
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
  const fail = useFailure(onUnauthorized);

  const filters = useMemo<LogFilters>(() => ({
    ...applied,
    upstreamId: applied.upstreamId.replace(/^0+(?=\d)/, ""),
    clientType: clientFilter,
    status: statusFilter,
  }), [applied, clientFilter, statusFilter]);

  const load = useCallback(async (cursor?: LogCursor) => {
    const request = requests.start();
    const streamedBefore = streamNewest.current;
    setLoading(true);
    try {
      const loaded = await listLogs({
        ...filters, limit: pageSize, beforeCreatedAt: cursor?.created_at, beforeId: cursor?.id,
      }, request.signal);
      if (!request.current()) return;
      setPage(loaded);
      // 只计入查询发出前已提交的推送，不能拿完成时的值覆盖查询期间的新行。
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
    let current = true;
    listLogClientTypes().then((types) => { if (current) setClientTypes(types); }).catch(() => {});
    return () => { current = false; };
  }, []);

  const onResync = useCallback(() => {
    if (onLatestPage) void load();
    else setMissedNew(true);
  }, [load, onLatestPage]);
  const stream = useLogStream(true, onResync);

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

  function goLatest() { setCursors([]); setMissedNew(false); }
  return {
    logs, loading, error, active, activeLatest, activeTotal, clientOptions,
    connected: stream.connected, rpm: stream.rpm ?? page?.recent_rpm ?? null, tpm: stream.tpm ?? page?.recent_tpm ?? null,
    inputs, changeInput, options, clientFilter, statusFilter,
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
