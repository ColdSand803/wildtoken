import assert from "node:assert/strict";
import { readFileSync, readdirSync } from "node:fs";
import test from "node:test";

const root = new URL("../", import.meta.url);
const packs = readdirSync(new URL("themes/", root), { withFileTypes: true })
  .filter((entry) => entry.isDirectory())
  .map((entry) => [entry.name, `themes/${entry.name}/theme.css`]);
const themes = [
  ["dark", "static/css/dark-theme.css"],
  ["light", "static/css/light-theme.css"],
  ...packs,
];

/* 列数写死的话，控制台加了视图而漏改一个主题，那个主题的底栏就会折成两行，盖住页面
   末尾。ark 就这样坏过：视图已有八个，它还写着五列。 */
for (const [theme, file] of themes) {
  test(`${theme} 的手机底栏一个视图占一格，不写列数`, () => {
    const css = readFileSync(new URL(file, root), "utf8");
    const docks = [...css.matchAll(/\.topbar-nav \{([^}]*display: grid;[^}]*)\}/g)];
    assert.equal(docks.length, 1, `${file} 里应有且只有一处把导航排成网格`);

    const [, rules] = docks[0];
    assert.match(rules, /grid-auto-flow: column;/);
    assert.match(rules, /grid-auto-columns: minmax\(0, 1fr\);/);
    assert.doesNotMatch(rules, /grid-template-columns/);
  });
}
