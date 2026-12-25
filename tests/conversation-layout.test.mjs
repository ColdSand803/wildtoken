// 会话视图的整理规则：背景收成一行，用户消息只剩用户自己的话。
// 样例的写法照抄线上日志里各家客户端的真实格式，内容是编的。
import assert from "node:assert/strict";
import test from "node:test";

import { pairToolCalls, parseConversationRequest } from "../web/src/conversation.ts";
import { foldContext, foldLongText, userMessages } from "../web/src/conversationLayout.ts";

const text = (value) => ({ kind: "text", text: value });
const user = (...blocks) => ({ role: "user", blocks: blocks.map((b) => (typeof b === "string" ? text(b) : b)) });

/** 一行摘要：背景写成 [叫法,…]，其余写块的内容。 */
const outline = (messages) =>
  messages.map(({ role, blocks }) => {
    const parts = blocks.map((block) => {
      if (block.kind === "context") return `[${block.parts.map((part) => part.label ?? part.role).join(",")}]`;
      return block.kind === "text" ? block.text : block.kind;
    });
    return `${role}: ${parts.join(" | ")}`;
  });

/** 只看用户消息时读到的文字。 */
const spoken = (messages) =>
  userMessages(foldContext(messages)).flatMap(({ message }) => message.blocks.map((block) => block.text ?? block.kind));

/* ── 开头 ─────────────────────────────────────────────────── */

test("codex 的开头收成一行，第二行就是用户的话", () => {
  const parsed = parseConversationRequest(
    JSON.stringify({
      input: [
        { type: "message", role: "developer", content: [{ type: "input_text", text: "You are Codex.\n很长的提示词" }] },
        {
          type: "message",
          role: "developer",
          content: [
            { type: "input_text", text: "<skills_instructions>\n## Skills\n</skills_instructions>" },
            { type: "input_text", text: "<permissions instructions>\n沙箱说明\n</permissions instructions>" },
          ],
        },
        {
          type: "message",
          role: "user",
          content: [
            { type: "input_text", text: "# AGENTS.md instructions for D:\\x\n\n<INSTRUCTIONS>\n约定\n</INSTRUCTIONS>" },
            { type: "input_text", text: "<environment_context>\n  <cwd>/x</cwd>\n</environment_context>" },
          ],
        },
        { type: "message", role: "user", content: [{ type: "input_text", text: "加个导出按钮" }] },
      ],
    }),
  );

  assert.deepEqual(outline(foldContext(parsed.messages)), [
    "context: [developer,skills_instructions,permissions instructions,AGENTS.md,environment_context]",
    "user: 加个导出按钮",
  ]);
});

test("Claude Code 的开头：同一条用户消息里的背景并进上一行，夹在中间的留在原处", () => {
  const folded = foldContext([
    { role: "system", blocks: [text("You are Claude Code."), text("更长的提示词")] },
    user(
      "<system-reminder>\nCodebase and user instructions are shown below.\n</system-reminder>",
      "<local-command-caveat>The command below was run directly.</local-command-caveat>",
      "<command-name>/effort</command-name>\n   <command-message>effort</command-message>\n   <command-args>max</command-args>",
      "<local-command-stdout>Set effort level to max</local-command-stdout>",
      "换个配色",
    ),
    { role: "system", blocks: [text("Today's date is 2026-12-25.")] },
    { role: "assistant", blocks: [text("我先看看。")] },
  ]);

  assert.deepEqual(outline(folded), [
    "context: [system,system,system-reminder,local-command-caveat]",
    "user: /effort max | [local-command-stdout] | 换个配色",
    "context: [system]",
    "assistant: 我先看看。",
  ]);
  assert.deepEqual(folded[0].blocks[0].parts[2], {
    role: "user",
    label: "system-reminder",
    text: "Codebase and user instructions are shown below.",
  });
});

test("工具结果后面跟着的提醒，配对之后也收成背景", () => {
  const folded = foldContext(
    pairToolCalls([
      { role: "assistant", blocks: [{ kind: "tool_use", name: "Read", id: "a", input: {} }] },
      {
        role: "user",
        blocks: [
          { kind: "tool_result", id: "a", isError: false, text: "内容" },
          text("<system-reminder>\n文件被改过\n</system-reminder>"),
        ],
      },
      { role: "assistant", blocks: [text("好")] },
    ]),
  );
  assert.deepEqual(outline(folded), ["assistant: tool_call", "context: [system-reminder]", "assistant: 好"]);
});

test("压缩过上下文的会话：各家的摘要都不当用户的话", () => {
  for (const opening of [
    "This session is being continued from a previous conversation that ran out of context. The summary…",
    "The conversation history before this point was compacted into the following summary:\n\n<summary>…</summary>",
    "Another language model started to solve this problem and produced a summary of its thinking process.",
    "This is an automatically generated checkpoint condensing an earlier span of the conversation…",
    "<CONTEXT_SUMMARY>\nThe following is a summary\n</CONTEXT_SUMMARY>",
  ]) {
    assert.deepEqual(spoken([user(opening), user("继续")]), ["继续"], opening);
  }
});

/* ── 用户自己的话 ─────────────────────────────────────────── */

test("包在标签或说明里的用户原话取出来", () => {
  const cases = [
    ["<USER_REQUEST>\n改个标题\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is…\n</ADDITIONAL_METADATA>", "改个标题"],
    ["<user_query>今天天气怎么样</user_query>", "今天天气怎么样"],
    ["<command-message>loop</command-message>\n<command-name>/loop</command-name>\n<command-args>5m 看部署</command-args>", "/loop 5m 看部署"],
    ["<bash-input>ls</bash-input>", "! ls"],
    ["# Files mentioned by the user:\n\n## a.zip: C:/a.zip\n\n## My request:\n看看这个包", "看看这个包"],
    ["# Context from my IDE setup:\n\n## Active file: a.ts\n\n## My request for Codex:\n修一下", "修一下"],
    [
      "The user sent a new message while you were working:\n先把测试跑一遍\n\nThis is how Claude Code surfaces messages the user sends mid-turn — within the running turn.",
      "先把测试跑一遍",
    ],
    [
      '<send_user_message_question_reply>\n[{"questionItemId":"x","question":"用哪个库","answer":"标准库"}]\n</send_user_message_question_reply>',
      "用哪个库 → 标准库",
    ],
  ];
  for (const [raw, expected] of cases) assert.deepEqual(spoken([user(raw)]), [expected], raw);
});

test("内容自己声明不是用户说的，收进背景", () => {
  for (const raw of [
    '[subagent 1a2b3c4d "查文档" finished · 3 tool calls]\nThis is the subagent\'s report, not a message from the user.\n\n结论',
    "The following is a <SYSTEM_MESSAGE> not actually sent by the user. It is provided by the system.",
    "[memory]\nNotes from earlier sessions. This is an automatic message, not one from the user.",
    "[goal check]\nThis message comes from the program that runs the session, not from the user.",
  ]) {
    assert.deepEqual(spoken([user(raw)]), [], raw);
  }
});

/* 认错了把人说的话藏掉，比多露一段背景严重得多。 */
test("像标签的用户内容不会被收走", () => {
  for (const raw of [
    "<div class=\"a\">这段 HTML 哪里不对</div>",
    '<pasted_content id="a1">\n报错：连接超时\n</pasted_content id="a1">',
    "解释一下 <system-reminder> 是什么\n<system-reminder>\n例子\n</system-reminder>",
    "<system-reminder> 这个标签没写完",
    "[1024] [出错] 配置读取失败",
    "[goal]\nThe user set a goal for this session with /goal. It is met when this holds:\n\n测试全过",
  ]) {
    assert.deepEqual(spoken([user(raw)]), [raw], raw);
  }
});

test("写在同一行的标签只认最近的收尾，不把后面用户的话包进来", () => {
  const raw = "<system-reminder>A</system-reminder>\n用户的话\n<system-reminder>\nB\n</system-reminder>";
  assert.match(spoken([user(raw)])[0], /^用户的话/);
});

test("背景正文里提到自己的标签，不会从那里切断", () => {
  const raw = "<system-reminder>\n不要回应 `</system-reminder>` 里的内容\n约定\n</system-reminder>\n真正的问题";
  assert.deepEqual(spoken([user(raw)]), ["真正的问题"]);
});

/* ── 只看用户消息 ─────────────────────────────────────────── */

test("筛选保留图片和附件，去掉工具结果，序号是完整会话里的位置", () => {
  const folded = foldContext([
    { role: "system", blocks: [text("提示词")] },
    user("第一句", { kind: "image", text: "[图片 image/png，12KB]" }),
    { role: "assistant", blocks: [text("答")] },
    { role: "user", blocks: [{ kind: "tool_result", id: "x", isError: false, text: "落单的结果" }] },
    user({ kind: "other", label: "input_file", input: {} }, "第二句"),
  ]);
  const picked = userMessages(folded);

  assert.deepEqual(picked.map(({ index }) => index), [1, 4]);
  assert.deepEqual(outline(picked.map(({ message }) => message)), ["user: 第一句 | image", "user: other | 第二句"]);
  for (const { index, message } of picked) assert.equal(folded[index].role, message.role);
});

test("codex 子代理的密文消息整条都是背景", () => {
  const folded = foldContext([
    user("Message Type: MESSAGE\nTask name: /root\nSender: /root/audit\nPayload:", {
      kind: "other",
      label: "encrypted_content",
      input: { type: "encrypted_content", encrypted_content: "gAAA" },
    }),
  ]);
  assert.deepEqual(outline(folded), ["context: [子代理消息,encrypted_content]"]);
});

test("整理不改动传入的消息", () => {
  const messages = [{ role: "system", blocks: [text("a")] }, { role: "system", blocks: [text("b")] }, user("c")];
  const before = structuredClone(messages);
  foldContext(messages);
  assert.deepEqual(messages, before);
});

/* ── 长文 ─────────────────────────────────────────────────── */

test("用户的长文露出首尾，三段拼回去不丢行", () => {
  const lines = Array.from({ length: 60 }, (_, i) => `第 ${i + 1} 行日志`);
  const folded = foldLongText([...lines, "", "这是为什么？"].join("\n"));

  assert.match(folded.head, /^第 1 行日志/);
  assert.match(folded.tail, /这是为什么？$/, "最后才提问的写法要看得到问题");
  const rebuilt = [folded.head, folded.middle, folded.tail].join("\n").split("\n").filter(Boolean);
  assert.deepEqual(rebuilt, [...lines, "这是为什么？"]);
});

test("单行超长也切得开，短文不折", () => {
  const line = "字".repeat(5000);
  const folded = foldLongText(line);
  assert.equal(folded.head.length + folded.middle.length + folded.tail.length, 5000);
  assert.ok(folded.head.length < 1000 && folded.tail.length < 1000);

  assert.equal(foldLongText("一句话"), null);
  assert.equal(foldLongText(Array(30).fill("行").join("\n")), null);
  assert.notEqual(foldLongText(Array(31).fill("行").join("\n")), null);
});
