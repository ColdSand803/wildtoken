// 日志页客户端下拉：服务端清单、页面上的行、当前选中值合在一起，探测类放最后。
import assert from "node:assert/strict";
import test from "node:test";

import { clientLabel, clientTypeOptions } from "../web/src/clientTypes.ts";

test("清单里的类型按名称排，探测类单独一组", () => {
  const options = clientTypeOptions(["pi", "axonhub", "channel-test", "claude", "balance"], [], "");
  assert.deepEqual(options.clients, ["axonhub", "claude", "pi"]);
  assert.deepEqual(options.probes, ["balance", "channel-test"]);
});

test("清单之后流进来的新类型也能选", () => {
  const options = clientTypeOptions(["pi"], ["dsh", "pi", "model-test"], "");
  assert.deepEqual(options.clients, ["dsh", "pi"]);
  assert.deepEqual(options.probes, ["model-test"]);
});

test("当前筛选值不在清单里也保留，空值不成项", () => {
  assert.deepEqual(clientTypeOptions([], [], "evo").clients, ["evo"]);
  assert.deepEqual(clientTypeOptions([], [""], ""), { clients: [], probes: [] });
});

test("声明的客户端与识别结果不同时两个都写", () => {
  assert.equal(clientLabel({ declared_client: "evo", client_type: "pi" }), "evo → pi");
  assert.equal(clientLabel({ declared_client: "evo", client_type: "unknown" }), "evo → unknown");
});

test("声明与识别是同一个，或没声明，只写一个", () => {
  assert.equal(clientLabel({ declared_client: "Pi", client_type: "pi" }), "Pi");
  assert.equal(clientLabel({ declared_client: null, client_type: "codex-tui" }), "codex-tui");
  assert.equal(clientLabel({ declared_client: "  ", client_type: "pi" }), "pi");
  // 旧版服务端的在途请求没有这个字段，类型也可能还没识别出来。
  assert.equal(clientLabel({ client_type: "" }), "unknown");
});
