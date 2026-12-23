import { Fragment, useLayoutEffect, useRef, useState } from "react";
import type { KeyboardEvent } from "react";

import { anchorListbox } from "../driver/anchorListbox";

export interface FilterOption {
  value: string;
  label: string;
  group?: string;
}

interface Props {
  id: string;
  label: string;
  value: string;
  options: readonly FilterOption[];
  onChange: (value: string) => void;
  input?: {
    placeholder: string;
    kind: "search" | "channel" | "option";
    title?: string;
    masked?: boolean;
  };
}

export function FilterSelect({ id, label, value, options, onChange, input }: Props) {
  const field = useRef<HTMLInputElement>(null);
  const button = useRef<HTMLButtonElement>(null);
  const panel = useRef<HTMLDivElement>(null);
  const [editing, setEditing] = useState(false);
  const [open, setOpen] = useState(false);
  const [highlight, setHighlight] = useState<string | null>(null);
  const panelId = input ? `${id}-options` : `${id}-panel`;
  const available = !input?.masked && options.length > 0;
  const expanded = available && open;
  const needle = input && expanded ? value.trim().toLowerCase() : "";
  const choices = needle ? options.filter((item) => item.label.toLowerCase().includes(needle)) : options;
  const active = choices.findIndex((item) => item.value === highlight);
  const selected = options.find((item) => item.value === value);

  function show() {
    setHighlight(input ? null : value);
    setOpen(true);
  }

  function choose(next: string) {
    onChange(next);
    (field.current ?? button.current)?.focus({ preventScroll: true });
    setOpen(false);
  }

  useLayoutEffect(() => {
    const trigger = field.current ?? button.current;
    if (!expanded || !trigger || !panel.current) return;
    return anchorListbox(trigger, panel.current, input ? 240 : 200, () => setOpen(false));
  }, [expanded, Boolean(input)]);

  useLayoutEffect(() => {
    if (!expanded || !panel.current) return;
    if (active < 0) panel.current.scrollTop = 0;
    else panel.current.querySelector(".is-active")?.scrollIntoView({ block: "nearest" });
  }, [expanded, active, needle]);

  function onKeyDown(event: KeyboardEvent<HTMLElement>) {
    if (event.nativeEvent.isComposing) return;
    const { key } = event;
    if (key === "Escape" && expanded) {
      event.preventDefault();
      setOpen(false);
    } else if (key === "ArrowDown" || key === "ArrowUp") {
      event.preventDefault();
      if (!choices.length) return;
      const down = key === "ArrowDown";
      const current = expanded ? active : choices.findIndex((item) => item.value === value);
      const next = current < 0 ? (down ? 0 : choices.length - 1)
        : (current + (down ? 1 : -1) + choices.length) % choices.length;
      setHighlight(choices[next].value);
      setOpen(true);
    } else if (!input && expanded && (key === "Home" || key === "End")) {
      event.preventDefault();
      setHighlight(choices[key === "Home" ? 0 : choices.length - 1].value);
    } else if (expanded && (key === "Enter" || (!input && key === " "))) {
      event.preventDefault();
      if (active >= 0) choose(choices[active].value);
      else setOpen(false);
    }
  }

  const combo = available ? {
    role: "combobox",
    "aria-expanded": expanded,
    "aria-controls": expanded ? panelId : undefined,
    "aria-activedescendant": expanded && active >= 0 ? `${panelId}-${active}` : undefined,
    onKeyDown,
  } : {};
  const variant = input ? `log-filter log-filter-${input.kind}` : "filter-select";

  return (
    <div className={variant}>
      {input?.kind === "channel" && <span className="log-filter-prefix" aria-hidden="true">#</span>}
      {input ? (
        <input
          {...combo}
          ref={field}
          id={id}
          type={input.kind === "search" ? "search" : input.masked && editing ? "password" : "text"}
          inputMode={input.kind === "channel" ? "numeric" : undefined}
          maxLength={input.kind === "channel" ? undefined : 200}
          autoComplete="off"
          spellCheck={false}
          aria-label={label}
          aria-autocomplete={available ? "list" : undefined}
          placeholder={input.placeholder}
          title={input.title}
          value={input.masked && value && !editing ? "******" : value}
          onFocus={() => { setEditing(true); show(); }}
          onClick={show}
          onBlur={() => { setEditing(false); setOpen(false); }}
          onChange={({ target }) => {
            onChange(input.kind === "channel" ? target.value.replace(/\D/g, "") : target.value);
            if (target === document.activeElement) show();
          }}
        />
      ) : (
        <button
          {...combo}
          ref={button}
          id={`${id}-trigger`}
          type="button"
          className="secondary filter-select-trigger"
          aria-label={label}
          title={selected?.label}
          onClick={() => expanded ? setOpen(false) : show()}
          onBlur={() => setOpen(false)}
        >
          <span className="filter-select-value">{selected?.label}</span>
        </button>
      )}
      {input && value && (
        <button type="button" className="ghost icon-close" aria-label={`清空${input.placeholder}`}
          title={`清空${input.placeholder}`} onClick={() => choose("")}>
          <svg className="dialog-icon" viewBox="0 0 16 16" aria-hidden="true">
            <path d="M4 4l8 8M12 4L4 12" />
          </svg>
        </button>
      )}
      {expanded && (
        <div ref={panel} id={panelId} className="select-panel filter-select-options" popover="manual"
          role="listbox" aria-label={label} onMouseDown={(event) => event.preventDefault()}>
          {choices.length === 0 && <div className="select-panel-empty">无匹配选项</div>}
          {choices.map((option, index) => (
            <Fragment key={option.value}>
              {option.group && option.group !== choices[index - 1]?.group && (
                <div className="select-panel-group-label">{option.group}</div>
              )}
              <button
                type="button" role="option" tabIndex={-1}
                id={`${panelId}-${index}`} data-select-value={option.value}
                aria-selected={option.value === value}
                className={[index === active && "is-active", option.value === value && "is-selected"].filter(Boolean).join(" ")}
                onClick={() => choose(option.value)}
              >
                {option.label}
              </button>
            </Fragment>
          ))}
        </div>
      )}
    </div>
  );
}
