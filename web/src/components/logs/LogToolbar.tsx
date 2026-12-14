import { useMemo } from "react";

import type { LogInputs } from "../../logFilter";
import type { LogQuery } from "../../useLogQuery";
import { ColumnMenu } from "../ColumnMenu";
import { FilterSelect } from "../FilterSelect";
import type { FilterOption } from "../FilterSelect";
import { COLUMNS } from "./columns";
import type { ColumnKey } from "./columns";

const STATUS_OPTIONS: FilterOption[] = [
  { value: "", label: "全部状态" },
  { value: "2xx", label: "2xx" },
  { value: "4xx", label: "4xx" },
  { value: "5xx", label: "5xx" },
  { value: "none", label: "无响应" },
];

function LogTextFilter({ field, label, query, masked = false }: {
  field: keyof LogInputs;
  label: string;
  query: LogQuery;
  masked?: boolean;
}) {
  const search = field === "search";
  const channel = field === "upstreamId";
  const values = search || channel || masked ? undefined : query.options[field];
  const options = useMemo(() => values?.map((value) => ({ value, label: value })) ?? [], [values]);

  return (
    <FilterSelect
      id={`log-${field}`}
      label={search ? "跨属性搜索日志" : `按${label}筛选日志`}
      input={{
        placeholder: label, kind: search ? "search" : channel ? "channel" : "option", masked,
        title: search ? "搜索模型、渠道、令牌、IP、错误、日志 ID 或状态码" : undefined,
      }}
      value={query.inputs[field]}
      options={options}
      onChange={(value) => query.changeInput(field, value)}
    />
  );
}

export function LogToolbar({
  query,
  visible,
  onToggleColumn,
  sensitiveHidden,
  onToggleSensitive,
}: {
  query: LogQuery;
  visible: Record<ColumnKey, boolean>;
  onToggleColumn: (key: ColumnKey) => void;
  sensitiveHidden: boolean;
  onToggleSensitive: () => void;
}) {
  const clients = useMemo<FilterOption[]>(() => [
    { value: "", label: "全部客户端" },
    ...query.clientOptions.clients.map((type) => ({ value: type, label: type })),
    ...query.clientOptions.probes.map((type) => ({ value: type, label: type, group: "控制台探测" })),
  ], [query.clientOptions]);

  return (
    <div className="log-toolbar">
      <div className="log-search-fields">
        <LogTextFilter field="search" label="跨属性搜索" query={query} />
        <LogTextFilter field="upstreamId" label="渠道 ID" query={query} />
        <LogTextFilter field="tokenName" label="令牌" query={query} masked={sensitiveHidden} />
        <LogTextFilter field="model" label="模型" query={query} />
        <LogTextFilter field="upstreamName" label="渠道名" query={query} masked={sensitiveHidden} />
        <LogTextFilter field="clientIP" label="客户端 IP" query={query} />
      </div>
      <FilterSelect
        id="log-client-select"
        label="按客户端筛选日志"
        value={query.clientFilter}
        options={clients}
        onChange={query.changeClient}
      />
      <FilterSelect
        id="log-status-select"
        label="按状态码筛选日志"
        value={query.statusFilter}
        options={STATUS_OPTIONS}
        onChange={query.changeStatus}
      />
      <ColumnMenu label="日志列显示" columns={COLUMNS} visible={visible} onToggle={onToggleColumn} />
      <button
        type="button"
        className={`secondary ghost log-sensitive-toggle${sensitiveHidden ? " is-active" : ""}`}
        aria-pressed={sensitiveHidden}
        aria-label={sensitiveHidden ? "敏感信息已屏蔽，点击显示" : "敏感信息显示中，点击屏蔽"}
        title={sensitiveHidden ? "敏感信息已屏蔽" : "点击屏蔽令牌与渠道名"}
        onClick={onToggleSensitive}
      >
        <svg viewBox="0 0 24 24" aria-hidden="true">
          <path className="log-sensitive-eye" d="M2 12s3.5-7 10-7 10 7 10 7-3.5 7-10 7-10-7-10-7z" />
          <circle cx="12" cy="12" r="3" />
          {sensitiveHidden ? <line className="log-sensitive-slash" x1="3" y1="3" x2="21" y2="21" /> : null}
        </svg>
      </button>
      <div className="actions toolbar-actions">
        <span className={`live-indicator${query.connected ? " is-live" : ""}`}>
          <span className="live-dot" aria-hidden="true" />
          <span className="live-label">{query.connected ? "实时" : "已断开"}</span>
        </span>
        <button type="button" className="secondary" onClick={() => void query.reload()}>
          {query.loading ? "刷新中…" : "刷新"}
        </button>
      </div>
    </div>
  );
}

const PAGE_SIZE_OPTIONS = [20, 50, 100, 200].map((size) => ({ value: String(size), label: String(size) }));

export function LogPager({ query }: { query: LogQuery }) {
  return (
    <div className="pager log-pager">
      <div className="pager-meta">
        <span className="pager-meta-text">第 {query.pageNumber} 页</span>
        <div className="pager-size-field">
          <span className="pager-size-label">每页</span>
          <FilterSelect
            id="log-page-size"
            label="日志每页条数"
            value={String(query.pageSize)}
            options={PAGE_SIZE_OPTIONS}
            onChange={(value) => query.changePageSize(Number(value))}
          />
        </div>
      </div>
      <div className="pager-actions">
        <button type="button" className="secondary" disabled={query.onLatestPage} onClick={query.goLatest}>首页</button>
        <button type="button" className="secondary" disabled={query.onLatestPage} onClick={query.previousPage}>上一页</button>
        <button type="button" className="secondary" disabled={!query.hasMore} onClick={query.nextPage}>下一页</button>
      </div>
    </div>
  );
}
