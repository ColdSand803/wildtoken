import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import test from "node:test";

const root = new URL("../", import.meta.url);

function stylesheets() {
  const files = readdirSync(new URL("static/css/", root))
    .filter((name) => name.endsWith(".css"))
    .map((name) => `static/css/${name}`);
  for (const pack of readdirSync(new URL("themes/", root), { withFileTypes: true })) {
    if (pack.isDirectory()) files.push(`themes/${pack.name}/theme.css`);
  }
  return files.sort();
}

/** 样式表里每条规则的选择器列表，空白已合并。 */
function selectorLists(css) {
  const lists = [];
  for (const match of css.matchAll(/([^{}]+)\{/g)) {
    lists.push(match[1].replace(/\s+/g, " ").trim());
  }
  return lists;
}

// 弹窗标题栏的图标是一组：刷新、最大化/还原、关闭。主题把其中两个当一组处理、漏了
// 第三个，那个按钮就会套上主题给普通按钮的样式，好几个主题包里那是不透明的填充，图标
// 随之看不见。`:not()` 列表同理，而且更糟：没列进排除项，正是套上主按钮样式的原因。
// 只写单个图标的规则是有意的例外：关闭有自己的危险色，最大化有自己的填充，还要切换
// 还原图形。
test("every rule styling the whole dialog icon family covers refresh too", () => {
  const offenders = [];

  for (const file of stylesheets()) {
    const css = readFileSync(new URL(file, root), "utf8");
    for (const selector of selectorLists(css)) {
      if (!selector.includes(".icon-close") || !selector.includes(".icon-maximize")) continue;
      if (selector.includes(".icon-refresh")) continue;
      offenders.push(`${file}: ${selector.slice(0, 120)}`);
    }
  }

  assert.deepEqual(
    offenders,
    [],
    `these rules style close and maximize but not refresh:\n${offenders.join("\n")}`,
  );
});

test("the refresh button reuses the shared dialog icon chrome", () => {
  const css = readFileSync(new URL("static/css/forms-dialogs.css", root), "utf8");

  assert.match(css, /\.icon-refresh \.dialog-icon/);
  assert.match(css, /\.icon-refresh\.is-busy \.dialog-icon \{[^}]*animation:/);
  // 基础规则把禁用的按钮标成 not-allowed；忙碌时用 progress。
  assert.match(css, /\.icon-refresh:disabled \{[^}]*cursor: default/);
});

test("compact density leaves the dialog head icons at their square size", () => {
  const css = readFileSync(new URL("static/css/enhancements.css", root), "utf8");
  const compactRule = selectorLists(css).find(
    (selector) => selector.startsWith('html[data-density="compact"] button:not('),
  );

  assert.ok(compactRule, "the compact button rule must exist");
  for (const icon of [".icon-close", ".icon-maximize", ".icon-refresh"]) {
    assert.ok(compactRule.includes(`:not(${icon})`), `compact rule must exempt ${icon}`);
  }
});
