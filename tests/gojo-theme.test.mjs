import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

const read = (file) => readFileSync(new URL(`../${file}`, import.meta.url), "utf8");
const manifest = JSON.parse(read("themes/gojo/theme.json"));
const css = read("themes/gojo/theme.css");
const themeModule = read("web/src/theme.ts");
const consoleHtml = read("web/index.html");

test("Gojo manifest exposes the Limitless palette", () => {
  assert.deepEqual(manifest, {
    id: "gojo",
    label: "五条悟",
    css: "theme.css",
    swatch: ["#070910", "#63dcff"],
    version: "1.1.0",
    description: "Satoru Gojo character theme with a blindfold rail, Six Eyes focus states, and blue-red-violet Limitless fields.",
  });
});

test("Gojo defines a scoped Six Eyes theme without external assets", () => {
  assert.match(css, /html\[data-theme="gojo"\]\s*\{/);
  for (const token of [
    "--bg: #070910;",
    "--panel-solid: #0d101a;",
    "--text: #f7f9ff;",
    "--accent: #63dcff;",
    "--gojo-red: #ff6178;",
    "--gojo-purple: #a983ff;",
  ]) {
    assert.ok(css.includes(token), `missing ${token}`);
  }
  // 侧栏开头是名字；这个主题包不画产品标志。
  assert.match(css, /\.brand-mark \{\s*display: none;\s*\}/);
  assert.match(css, /body::before[\s\S]*repeating-radial-gradient/);
  assert.doesNotMatch(css, /url\(["']?https?:/);
});

test("Gojo covers every console view with a distinct domain mark", () => {
  const views = ["dashboard", "upstreams", "logs", "tokens", "groups", "debug", "images", "settings"];
  for (const view of views) {
    assert.match(css, new RegExp(`\\[data-view="${view}"\\]`), `missing ${view}`);
  }
  const marks = [...css.matchAll(/--gojo-view-mark:\s*"([^"]+)"/g)].map((match) => match[1]);
  assert.equal(marks.length, views.length);
  assert.equal(new Set(marks).size, views.length);
});

/* 主题包要在两处登记：index.html 里的预绘制脚本，它先于 React 运行，免得默认主题
   闪一下；还有主题菜单读的运行时登记表。漏掉哪一处，都只有在浏览器里才看得出来。 */
test("Gojo is registered for both pre-paint and runtime theme selection", () => {
  const cssHref = "/theme-packs/gojo/theme.css";
  assert.ok(themeModule.includes(`gojo: "${cssHref}"`), "missing runtime pack entry");
  assert.ok(themeModule.includes('gojo: ["#070910", "#63dcff"]'), "missing swatch");
  assert.ok(consoleHtml.includes(`gojo: "${cssHref}"`), "missing pre-paint entry");
});

test("Gojo keeps the mobile dock stable and honors reduced motion", () => {
  assert.match(css, /grid-template-columns:\s*repeat\(8, minmax\(0, 1fr\)\)/);
  assert.match(css, /@media \(prefers-reduced-motion: reduce\)/);
  assert.match(css, /animation:\s*none !important/);
});

/* 相邻的几个主题包都给 .status-switch:focus-visible 设了 `outline: none`，却没补上
   别的，键盘用户看不见焦点落在这个开关上。这个主题包把焦点环移到了轨道上；从别的
   主题抄一段样式就很容易把它弄丢，所以在这里固定。 */
test("Gojo gives the status switch a keyboard focus indicator", () => {
  const rule = css.match(
    /\.status-switch:focus-visible \.status-switch-track \{[^}]+\}/,
  );
  assert.ok(rule, "the switch track has no :focus-visible rule");
  assert.match(rule[0], /border-color: var\(--focus\)/);
  assert.match(rule[0], /box-shadow:/);
  // 焦点不用阴影，避免被状态样式覆盖。
  assert.match(rule[0], /outline: 2px solid var\(--focus\)/);

  // 开关自己可以去掉轮廓，前提是轨道带着焦点环。
  const stripped = css.match(/\.status-switch:focus-visible \{[^}]+\}/);
  assert.ok(stripped, "expected an explicit :focus-visible rule on the switch");
});

test("Gojo renders the log and upstream view pickers with visible selected states", () => {
  const logPicker = css.match(/\.log-view-mode \{[^}]+\}/);
  assert.ok(logPicker, "missing log view picker container");
  assert.match(logPicker[0], /padding: 3px;/);
  for (const selector of [
    '.log-view-mode-button[aria-pressed="true"]:hover',
    '.view-toggle-btn.secondary.ghost[aria-pressed="true"]:focus-visible',
  ]) {
    const start = css.indexOf(selector);
    assert.notEqual(start, -1, `missing selected state: ${selector}`);
    const rule = css.slice(css.indexOf("{", start), css.indexOf("}", start));
    assert.match(rule, /background: (?!transparent)[^;]+;/);
    assert.match(rule, /border-color: (?!transparent)[^;]+;/);
    assert.match(rule, /color: [^;]+;/);
  }
  const focus = css.match(/\.log-view-mode-button:focus-visible \{[^}]+\}/);
  assert.ok(focus, "missing log view picker keyboard focus");
  assert.match(focus[0], /outline: 2px solid var\(--focus\)/);

  // 主操作只认显式的 .primary（5639f9c），日志视图切换不会再被全局规则刷成主按钮。
  assert.doesNotMatch(css, /button:not\(:where\(/, "a global primary-action rule is back");
  assert.match(css, /html\[data-theme="gojo"\] button\.primary\s*\{/);
});
