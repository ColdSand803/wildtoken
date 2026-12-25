import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import test from "node:test";

import { clientTypeOptions } from "../web/src/clientTypes.ts";

const read = (file) => readFileSync(new URL(`../${file}`, import.meta.url), "utf8");

const UPSTREAMS_SOURCE = "internal/handlers/upstreams.go";

/** 控制台给自己发出的请求记的 `client_type` 值。 */
function probeClientTypes() {
  const source = read(UPSTREAMS_SOURCE);
  const values = [...source.matchAll(/\bprobe[A-Za-z]+\s*=\s*"([a-z-]+)"/g)].map(
    (match) => match[1],
  );
  assert.notEqual(values.length, 0, "the probe client types must exist");
  return values;
}

test("every console probe client type sits in the log page filter's probe group", () => {
  // 筛选项列的是日志里出现过的类型，所以每种都选得到。探测类另有一份清单：Go 里
  // 加了新的探测类型、这份清单没跟上，它就会混进真实客户端。
  for (const value of probeClientTypes()) {
    assert.deepEqual(clientTypeOptions([value], [], "").probes, [value],
      `${value} must be grouped as a console probe`);
  }
});

test("every console outbound request goes through the logging helper", () => {
  const source = read(UPSTREAMS_SOURCE);

  // `HTTPClient.Do` 只该剩一处，就是 sendAndLogProbe 里的那个。多出来的，就是有
  // 请求到了上游却没留下日志行。
  const sendCalls = [...source.matchAll(/HTTPClient\.Do\(/g)].length;
  assert.equal(sendCalls, 1, "outbound requests must go through sendAndLogProbe");

  // 每种探测类型都要真的用到；有常量没用上，说明某个调用点归错了类。
  for (const value of probeClientTypes()) {
    const constant = [...source.matchAll(/\b(probe[A-Za-z]+)\s*=\s*"([a-z-]+)"/g)].find(
      (match) => match[2] === value,
    )?.[1];
    assert.match(
      source,
      new RegExp(`clientType:\\s+${constant}\\b`),
      `${constant} must be used by at least one call site`,
    );
  }
});
