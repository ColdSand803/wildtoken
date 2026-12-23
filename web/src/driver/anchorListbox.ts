// 进入顶层，避免日志表头和带 transform 的父容器遮挡菜单。
export function anchorListbox(anchor: HTMLElement, panel: HTMLElement, minWidth: number, close: () => void) {
  const margin = 8;
  const gap = 6;
  const viewport = window.visualViewport;

  function place() {
    const rect = anchor.getBoundingClientRect();
    const left = (viewport?.offsetLeft ?? 0) + margin;
    const top = (viewport?.offsetTop ?? 0) + margin;
    const right = left + (viewport?.width ?? window.innerWidth) - 2 * margin;
    const bottom = top + (viewport?.height ?? window.innerHeight) - 2 * margin;
    if (!rect.width || rect.bottom <= top || rect.top >= bottom) {
      close();
      return;
    }

    const width = Math.min(Math.max(rect.width, minWidth), right - left);
    panel.style.width = `${width}px`;
    panel.style.left = `${Math.max(left, Math.min(rect.left, right - width))}px`;

    const above = rect.top - gap - top;
    const below = bottom - rect.bottom - gap;
    const height = Math.min(320, panel.scrollHeight + panel.offsetHeight - panel.clientHeight);
    const flip = below < height && above > below;
    panel.style.maxHeight = `${Math.min(320, flip ? above : below)}px`;
    panel.style.top = `${flip ? rect.top - gap - panel.offsetHeight : rect.bottom + gap}px`;
  }

  function onScroll(event: Event) {
    if (event.target !== panel) place();
  }

  function onOutside(event: PointerEvent) {
    const target = event.target as Node;
    if (!anchor.contains(target) && !panel.contains(target)) close();
  }

  panel.showPopover();
  place();
  const observer = new ResizeObserver(place);
  observer.observe(anchor);
  observer.observe(panel);
  window.addEventListener("scroll", onScroll, true);
  window.addEventListener("resize", place);
  viewport?.addEventListener("resize", place);
  viewport?.addEventListener("scroll", place);
  document.addEventListener("pointerdown", onOutside);
  return () => {
    observer.disconnect();
    window.removeEventListener("scroll", onScroll, true);
    window.removeEventListener("resize", place);
    viewport?.removeEventListener("resize", place);
    viewport?.removeEventListener("scroll", place);
    document.removeEventListener("pointerdown", onOutside);
    if (panel.matches(":popover-open")) panel.hidePopover();
  };
}
