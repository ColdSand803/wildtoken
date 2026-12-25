/* 会话视图的整理：把背景收拢，挑出用户自己的话。

   请求里真正由人打的字只占一小部分。线上抽样：pi、codex 开头是 1.8 万到
   3.6 万字的 developer 消息；Claude Code 把 CLAUDE.md、环境、技能清单包成
   <system-reminder> 塞进用户消息；压缩过上下文的会话，第一条「用户消息」是
   一万到八万字的摘要。照角色平铺，开头全是这些。

   认不出的写法一律当用户的话：宁可多露一段，也不能把人说的话藏了。

   纯函数，不碰 DOM。渲染在 components/Conversation.tsx。 */

// 带 .ts 扩展名：测试用 node 直接加载这个文件。
import type { Block, Message } from "./conversation.ts";

/** 背景行的角色名。它不是协议里的角色，一行里可以混着系统、开发者和用户名下的内容。 */
export const CONTEXT_ROLE = "context";

/* ── 认出客户端注入的内容 ─────────────────────────────────── */

/**
 * 没有标签包着、靠开头那句认的背景。认出来就是整段，后面不会再跟用户的话。
 */
const CONTEXT_OPENINGS: ReadonlyArray<readonly [opening: RegExp, label: string]> = [
  // 压缩上下文之后接着干，依次是 Claude Code、pi、codex、dsh 的说法。
  [/^This session is being continued from a previous conversation\b/, "上文摘要"],
  [/^The conversation history before this point was compacted\b/, "上文摘要"],
  [/^Another language model started to solve this problem\b/, "上文摘要"],
  [/^This is an automatically generated checkpoint\b/, "上文摘要"],

  // Claude Code：技能正文、图片缩放说明。
  [/^Base directory for this skill:/, "技能说明"],
  [/^\[Image: (?:original|source)\b/, "图片信息"],

  // codex：项目说明；子代理互发，Message Type: FINAL_ANSWER / Task name: /root / Sender: …
  [/^# AGENTS\.md instructions\b/, "AGENTS.md"],
  [/^Message Type: \w+\nTask name: /, "子代理消息"],

  // dsh：环境、后台任务结束、换模型、图片存到了哪里。
  [/^Current runtime context\. This snapshot supersedes\b/, "运行环境"],
  [/^background job [\w-]+ \(/, "后台任务"],
  [/^\[model changed: /, "切换模型"],
  [/^Image "[^"\n]*" \(sha256:/, "图片信息"],

  // 扩展：pi 的目标（[TASK LIST — 2/4 tasks complete]）、memsearch。
  [/^\[(?:PI GOAL|GOAL CONFIRMATION|TASK LIST|This is the current goal policy)\b/, "目标进度"],
  [/^\[memsearch\] /, "memsearch"],
];

/**
 * 内容自己声明不是用户说的，只看开头几行。例：
 *   [subagent 1a2b3c4d …]\nThis is the subagent's report, not a message from the user.
 *   The following is a <SYSTEM_MESSAGE> not actually sent by the user.
 */
const NOT_FROM_USER = /\bnot (?:a message |one |actually sent |typed )?(?:from|by) the user\b/;
const DECLARATION_SPAN = 300;

/**
 * 客户端的标签名都带下划线或连字符：system-reminder、environment_context。HTML
 * 元素名两样都没有，用户贴一段网页源码不会误伤。单个词的例外列在后面。
 */
const CONTEXT_TAG = /[_-]|^(?:environment|skills?)$/;

/** 包着用户原话的标签：Antigravity 的 USER_REQUEST、Cursor 的 user_query。 */
const USER_TAG = /^user[_-](?:query|request|message|input|prompt)$/i;

/** 用户贴进来的内容，也是用户的话，原样留着。 */
const PASTED_TAG = "pasted_content";

/**
 * codex 把附件、选区写在用户的话前面：
 *   # Files mentioned by the user:
 *   ## a.zip: C:/Users/…/a.zip
 *   ## My request:
 *   看看这个包
 */
const REQUEST_HEADING = /^## My request(?: for Codex)?:[ \t]*$/m;

/**
 * Claude Code 把用户中途插的话夹在两句说明里：
 *   The user sent a new message while you were working:
 *   先把测试跑一遍
 *
 *   This is how Claude Code surfaces messages the user sends mid-turn — …
 */
const MID_TURN =
  /^The user sent a new message while you were working:\n([\s\S]*?)(?:\n\nThis is how Claude Code surfaces [\s\S]*)?$/;

/* ── 拆标签 ───────────────────────────────────────────────── */

interface LeadingTag {
  name: string;
  inner: string;
  rest: string;
}

/**
 * 读出开头那个标签包着的一段，没有标签或没有收尾时返回 null。
 *
 * 开头标签独占一行的，收尾也先找独占一行的：正文里顺嘴提到的
 * `</system-reminder>` 多半夹在句子中间，先认它会把一段切成两截。写在同一行的
 * 只认最近的收尾，再往后找会把用户的话一起包进来。
 */
function readLeadingTag(text: string): LeadingTag | null {
  // 名字允许带空格：codex 有 <permissions instructions>。限长是防超长文本反复回溯。
  const open = /^<([A-Za-z][\w.:-]*(?: [\w-]+){0,2})(?:\s[^<>]{0,1000})?>/.exec(text);
  if (!open) return null;
  const [whole, name] = open;
  // <pi_goal_continuation goal_id="…"/> 没有正文，标签本身就是内容。
  if (whole.endsWith("/>")) return { name, inner: whole, rest: text.slice(whole.length).trim() };

  const close = `</${name.replaceAll(".", "\\.")}(?:\\s[^<>]*)?>`;
  const body = text.slice(whole.length);
  const ownLine = /^\r?\n/.test(body) ? new RegExp(`\\n${close}`).exec(body) : null;
  const end = ownLine ?? new RegExp(close).exec(body);
  if (!end) return null;
  return {
    name,
    inner: body.slice(0, end.index).trim(),
    rest: body.slice(end.index + end[0].length).trim(),
  };
}

/** codex 提问的回执 [{question, answer}]，排成「问题 → 回答」；读不出来就原样。 */
function formatAnswers(inner: string): string {
  let items: unknown;
  try {
    items = JSON.parse(inner);
  } catch {
    return inner;
  }
  if (!Array.isArray(items)) return inner;

  const lines = items.map((item) => {
    const { question, answer } = (item ?? {}) as { question?: unknown; answer?: unknown };
    return typeof question === "string" && typeof answer === "string" ? `${question} → ${answer}` : null;
  });
  return lines.length > 0 && lines.every((line) => line !== null) ? lines.join("\n") : inner;
}

/** 有些标签里装的是用户的话，取出来；别的标签返回 null。 */
function wordsInTag({ name, inner }: LeadingTag): string | null {
  switch (name) {
    case "command-name":
    case "command-args":
      return inner;
    // 和 command-name 重复，不必再说一遍。
    case "command-message":
      return "";
    case "bash-input":
      return `! ${inner}`;
    case "send_user_message_question_reply":
      return formatAnswers(inner);
    default:
      return USER_TAG.test(name) ? inner : null;
  }
}

/** 整段都是背景时返回它的叫法，否则返回 null。 */
function contextLabel(text: string): string | null {
  const known = CONTEXT_OPENINGS.find(([opening]) => opening.test(text));
  if (known) return known[1];
  return NOT_FROM_USER.test(text.slice(0, DECLARATION_SPAN)) ? "自动消息" : null;
}

function contextBlock(role: string, label: string | null, text: string): Block {
  return { kind: "context", parts: [{ role, label, text }] };
}

/**
 * 把用户名下的一段文本拆成背景和用户的话，顺序不变。
 *
 * 只从开头往后剥标签，客户端都写在前面。用户的话中间引用的标签不动。
 */
function splitUserText(raw: string): Block[] {
  const blocks: Block[] = [];
  const say = (text: string) => {
    if (text) blocks.push({ kind: "text", text });
  };
  const context = (label: string, text: string) => {
    if (text) blocks.push(contextBlock("user", label, text));
  };

  let rest = raw.trim();
  for (let tag = readLeadingTag(rest); tag !== null; tag = readLeadingTag(rest)) {
    const words = wordsInTag(tag);
    const last = blocks.at(-1);
    // 斜杠命令的名字和参数分开发，拼回打出来的样子：/effort max
    if (tag.name === "command-args" && last?.kind === "text") last.text = `${last.text} ${tag.inner}`.trim();
    else if (words !== null) say(words);
    else if (tag.name === PASTED_TAG || !CONTEXT_TAG.test(tag.name)) break;
    else context(tag.name, tag.inner);
    rest = tag.rest;
  }

  const request = rest.startsWith("# ") ? REQUEST_HEADING.exec(rest) : null;
  if (request) {
    const heading = rest.slice(2, rest.indexOf("\n")).trim().replace(/:$/, "");
    context(heading, rest.slice(0, request.index).trim());
    say(rest.slice(request.index + request[0].length).trim());
    return blocks;
  }

  const midTurn = MID_TURN.exec(rest);
  const label = midTurn ? null : contextLabel(rest);
  if (label !== null) context(label, rest);
  else say(midTurn ? midTurn[1].trim() : rest);
  return blocks;
}

/** 一条消息里哪些是背景。系统和开发者的文本全是，助手和工具的一概不动。 */
function markContext({ role, blocks }: Message): Block[] {
  if (role === "system" || role === "developer") {
    return blocks.flatMap((block): Block[] => {
      if (block.kind !== "text") return [block];
      const text = block.text.trim();
      if (!text) return [];
      const tag = readLeadingTag(text);
      return [tag?.rest === "" ? contextBlock(role, tag.name, tag.inner) : contextBlock(role, null, text)];
    });
  }
  if (role !== "user") return blocks;
  return blocks.flatMap((block): Block[] => {
    if (block.kind === "text") return splitUserText(block.text);
    // codex 子代理消息的正文是密文，跟在说明后面单独一块。
    if (block.kind === "other" && block.label === "encrypted_content") {
      return [contextBlock(role, block.label, JSON.stringify(block.input))];
    }
    return [block];
  });
}

/* ── 收拢与筛选 ───────────────────────────────────────────── */

/** 挨着的背景并成一块。 */
function mergeContext(blocks: Block[]): Block[] {
  const out: Block[] = [];
  for (const block of blocks) {
    const last = out.at(-1);
    if (block.kind === "context" && last?.kind === "context") {
      out[out.length - 1] = { kind: "context", parts: [...last.parts, ...block.parts] };
    } else {
      out.push(block);
    }
  }
  return out;
}

/**
 * 把背景收成单独的行，挨着的并成一行，用户消息从用户自己的话开始。
 *
 * 例（codex 的开头）：
 *   开发者 You are Codex… / 开发者 <skills_instructions>… / 用户 # AGENTS.md… / 用户 加个导出按钮
 *   → 背景 [三段] / 用户 加个导出按钮
 *
 * 夹在用户两句话中间的背景留在原处，挪走会打乱先后。要在 pairToolCalls 之后调：
 * 它把结果吸走后剩下的 <system-reminder> 才露出来。
 */
export function foldContext(messages: Message[]): Message[] {
  const out: Message[] = [];
  for (const message of messages) {
    const [first, ...others] = mergeContext(markContext(message));
    if (!first) continue;
    if (first.kind !== "context") {
      out.push({ role: message.role, blocks: [first, ...others] });
      continue;
    }

    const above = out.at(-1);
    if (above?.role === CONTEXT_ROLE) above.blocks = mergeContext([...above.blocks, first]);
    else out.push({ role: CONTEXT_ROLE, blocks: [first] });
    if (others.length > 0) out.push({ role: message.role, blocks: others });
  }
  return out;
}

/** 一条消息和它在完整会话里的位置。 */
export interface PlacedMessage {
  index: number;
  message: Message;
}

/** 只留用户打的字、贴的图和附件。传入 foldContext 的结果，位置不重排。 */
export function userMessages(messages: Message[]): PlacedMessage[] {
  return messages.flatMap((message, index) => {
    if (message.role !== "user") return [];
    const blocks = message.blocks.filter(
      (block) => block.kind === "text" || block.kind === "image" || block.kind === "other",
    );
    return blocks.length > 0 ? [{ index, message: { role: message.role, blocks } }] : [];
  });
}

/* ── 长文 ─────────────────────────────────────────────────── */

/** 超过任意一项就算长文，大约是抽屉里的一屏。线上用户自己打的字极少到这个长度。 */
const LONG_CHARS = 2000;
const LONG_LINES = 30;

const HEAD = { lines: 8, chars: 600 };
const TAIL = { lines: 4, chars: 300 };

export interface FoldedText {
  head: string;
  middle: string;
  tail: string;
}

/** 前几行到哪里为止；第一行就超长的从行中间切。 */
function headEnd(text: string): number {
  let end = 0;
  for (let line = 0; line < HEAD.lines; line += 1) {
    const next = text.indexOf("\n", end);
    if (next < 0 || next > HEAD.chars) return end || HEAD.chars;
    end = next + 1;
  }
  return end;
}

/** 后几行从哪里开始；最后一行就超长的从行中间切。 */
function tailStart(text: string): number {
  let start = text.length;
  for (let line = 0; line < TAIL.lines; line += 1) {
    const newline = text.lastIndexOf("\n", start - 2);
    if (newline < 0 || text.length - newline - 1 > TAIL.chars) {
      return start < text.length ? start : text.length - TAIL.chars;
    }
    start = newline + 1;
  }
  return start;
}

/**
 * 用户名下的长文只露首尾，不长的返回 null。
 *
 * 这是上面那些规则的兜底：没认出来的摘要、子代理报告也不会糊满一屏。留尾巴是
 * 因为常有人先贴一大段日志，最后才提问。
 */
export function foldLongText(text: string): FoldedText | null {
  if (text.length <= LONG_CHARS && text.split("\n", LONG_LINES + 1).length <= LONG_LINES) return null;
  const from = headEnd(text);
  const to = tailStart(text);
  return {
    head: text.slice(0, from).trimEnd(),
    middle: text.slice(from, to).replace(/^\n+/, "").trimEnd(),
    tail: text.slice(to),
  };
}
