// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const state = vi.hoisted(() => ({ toasts: [], hold: null, hang: false, events: [], chats: [], apply: null }));

vi.mock("./Organize.css", () => ({}));
vi.mock("../app/AppContext.jsx", () => ({
  useApp: () => ({ me: { ai_configured: true, default_model: "m", vault: { path: "/v" } }, chats: state.chats, files: [], inbox: state.chats.length, reloadInbox: () => {}, flushEdits: async () => {}, notifyVaultChanged: () => {} }),
}));
vi.mock("../app/hooks.js", () => ({ useModels: () => ({ models: ["m"], labels: {}, default: "m" }) }));
vi.mock("../shell/Topbar.jsx", () => ({ TopbarActions: () => null }));
vi.mock("../ui/index.js", async (importOriginal) => ({
  ...(await importOriginal()),
  toast: { ok: (text) => state.toasts.push(["ok", text]), err: (text) => state.toasts.push(["err", text]) },
}));
vi.mock("../lib/api.js", () => ({
  api: { applyChangeset: (body) => state.apply(body) },
  stream: async (_url, _body, onEvent, signal) => {
    await state.hold;
    state.events.forEach(onEvent);
    if (!state.hang) return;
    await new Promise((_, reject) => signal.addEventListener("abort", () => reject(new DOMException("", "AbortError"))));
  },
}));

let root;
let host;
let Organize;

beforeEach(async () => {
  state.chats = [];
  state.toasts = [];
  state.hold = null;
  state.hang = false;
  state.apply = vi.fn(async () => ({ touched: ["B.md"] }));
  vi.resetModules(); // the run lives in the module
  Organize = (await import("./Organize.jsx")).default;
  host = document.body.appendChild(document.createElement("div"));
  root = createRoot(host);
});
afterEach(() => {
  act(() => root.unmount());
  host.remove();
});

const proposal = (op, path) => ({ event: "proposal", proposal: { op, path, reason: "", before: "旧\n", after: op === "delete" ? undefined : "新\n" } });
const skipped = { event: "status", message: "（1/4）A.md 没有写完", skipped: "A.md" };
const done = { event: "done", summary: "", chats: [] };

async function run(...events) {
  state.events = events;
  await act(async () => root.render(<Organize />));
  const start = [...host.querySelectorAll("button")].find((b) => b.textContent.includes("生成修改方案"));
  await act(async () => start.click());
}
const checked = () => Object.fromEntries([...host.querySelectorAll(".org-prop-head input")].map((box) => [box.getAttribute("aria-label"), box.checked]));

it("leaves deletions unselected once a note was skipped", async () => {
  await run(proposal("delete", "Before.md"), skipped, proposal("create", "B.md"), proposal("delete", "After.md"), done);
  expect(checked()).toEqual({ "应用：删除 Before.md": false, "应用：新建 B.md": true, "应用：删除 After.md": false });
  expect(host.textContent).toContain("（1/4）A.md 没有写完");
  expect(host.textContent).toContain("1 篇笔记没有写成");
});

it("selects deletions when nothing was skipped", async () => {
  await run(proposal("delete", "Old.md"), done);
  expect(checked()).toEqual({ "应用：删除 Old.md": true });
});

it("does not call the vault tidy when the only note was skipped", async () => {
  await run(skipped, done);
  expect(host.textContent).toContain("笔记没有写成");
  expect(host.textContent).not.toContain("知识库已经很整齐了");
});

it("says that nothing needs to change when nothing does", async () => {
  await run(done);
  expect(host.textContent).toContain("知识库已经很整齐了");
});

const keepsChats = "来源对话不会标记为已整理";
const chat = { path: "Chats/a.md", title: "a", status: "inbox", updated: "2026-12-25 10:00" };
async function applyAll() {
  const button = [...host.querySelectorAll("button")].find((b) => b.textContent.includes("应用选中的"));
  await act(async () => button.click());
  expect(state.apply).toHaveBeenCalledTimes(1);
  return state.apply.mock.calls[0][0];
}

it("does not mark the chats as organized when a note was skipped, and says so", async () => {
  state.chats = [chat];
  await run(skipped, proposal("create", "B.md"), done);
  expect(host.textContent).toContain(keepsChats);
  const body = await applyAll();
  expect(body.chats).toEqual([]);
  expect(body.operations.map((op) => op.path)).toEqual(["B.md"]);
});

it("marks the chats as organized when every note was written", async () => {
  state.chats = [chat];
  await run(proposal("create", "B.md"), done);
  expect(host.textContent).not.toContain(keepsChats);
  expect((await applyAll()).chats).toEqual(["Chats/a.md"]);
});

const rewrite = (path, before, after) => ({ event: "proposal", proposal: { op: "update", path, reason: "", before, after } });
const warning = "改动了原有文字的修改（哪怕只是更新日期）默认没有勾选";

it("leaves updates that remove text unselected once a note was skipped", async () => {
  const shortened = (path) => rewrite(path, "# RL\nPPO 的独有内容\n", "# RL\n[[PPO]]\n");
  await run(shortened("Before.md"), skipped, shortened("After.md"), rewrite("Longer.md", "# A\n", "# A\n新的一行\n"), proposal("create", "B.md"), done);
  expect(checked()).toEqual({
    "应用：修改 Before.md": false,
    "应用：修改 After.md": false,
    "应用：修改 Longer.md": true,
    "应用：新建 B.md": true,
  });
  expect(host.textContent).toContain(warning);
});

it("selects updates that remove text when nothing was skipped", async () => {
  await run(rewrite("A.md", "# A\n旧\n", "# A\n"), done);
  expect(checked()).toEqual({ "应用：修改 A.md": true });
  expect(host.textContent).not.toContain(warning);
});

/** Runs with the page closed and returns the toasts. */
async function runAway(...events) {
  let go;
  state.hold = new Promise((resolve) => (go = resolve));
  await run(...events);
  await act(async () => root.render(null));
  await act(async () => go());
  return state.toasts;
}

it("says with the page closed how many changes wait and how many notes are missing", async () => {
  const toasts = await runAway(proposal("create", "B.md"), skipped, proposal("create", "C.md"), done);
  expect(toasts).toEqual([["ok", "整理方案已生成：2 项修改，另有 1 篇笔记没有写成，回「整理知识库」确认"]]);
});

it("reports an error with the page closed only when no change was proposed", async () => {
  expect(await runAway(skipped, done)).toEqual([["err", "有 1 篇笔记没有写成，回「整理知识库」查看"]]);
});

const failure = { event: "error", message: "AI 请求失败（HTTP 429）" };
const shorter = rewrite("Big.md", "# 大\n要移走的内容\n", "# 大\n");
const stopRun = async () => {
  const button = [...host.querySelectorAll("button")].find((b) => b.textContent.trim() === "停止");
  await act(async () => button.click());
};

it.each(["error", "stop"])("treats a run that ends with %s like one with a skip", async (end) => {
  state.chats = [chat];
  state.hang = end === "stop";
  const events = [shorter, proposal("create", "B.md"), proposal("delete", "Old.md")];
  await run(...events, ...(end === "error" ? [failure] : []));
  if (end === "stop") await stopRun();
  expect(checked()).toEqual({ "应用：修改 Big.md": false, "应用：新建 B.md": true, "应用：删除 Old.md": false });
  expect(host.textContent).toContain(warning);
  expect(host.textContent).toContain("这次整理没有完成，来源对话不会标记为已整理");
  const body = await applyAll();
  expect(body.chats).toEqual([]);
  expect(body.operations.map((op) => op.path)).toEqual(["B.md"]);
});

const move = (path, to) => ({ event: "proposal", proposal: { op: "move", path, to, reason: "", before: "x\n" } });

it("leaves changes unselected that need the path of an unselected deletion", async () => {
  const events = [move("Inbox/c.md", "Inbox/a.md"), move("Inbox/a.md", "K/x.md"), proposal("delete", "K/x.md"), proposal("create", "K/x.md"), move("Inbox/b.md", "K/b.md")];
  await run(...events, skipped, done);
  expect([...host.querySelectorAll(".org-prop-head input")].map((box) => box.checked)).toEqual([false, false, false, false, true]);
  expect(host.textContent).toContain("要用到这些路径的移动和新建也没有勾选");
});

it("selects everything and marks the chats after an ordinary run", async () => {
  state.chats = [chat];
  const long = { event: "status", message: "（4/4）index.md 太长，AI 看不到全文，已跳过，请手动修改" };
  await run({ event: "plan", summary: "s", count: 4 }, shorter, proposal("delete", "K/x.md"), move("Inbox/a.md", "K/x.md"), long, done);
  expect(Object.values(checked())).toEqual([true, true, true]);
  expect(host.textContent).toContain("生成了 3 项修改，等你确认");
  expect(host.textContent).not.toMatch(/没有勾选|没有写成|没有完成|不会标记/);
  const body = await applyAll();
  expect(body.chats).toEqual(["Chats/a.md"]);
  expect(body.operations).toHaveLength(3);
});
