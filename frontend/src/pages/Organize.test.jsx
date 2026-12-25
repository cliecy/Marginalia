// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const state = vi.hoisted(() => ({ events: [], chats: [], apply: null }));

vi.mock("./Organize.css", () => ({}));
vi.mock("../app/AppContext.jsx", () => ({
  useApp: () => ({ me: { ai_configured: true, default_model: "m", vault: { path: "/v" } }, chats: state.chats, files: [], inbox: state.chats.length, reloadInbox: () => {}, flushEdits: async () => {}, notifyVaultChanged: () => {} }),
}));
vi.mock("../app/hooks.js", () => ({ useModels: () => ({ models: ["m"], labels: {}, default: "m" }) }));
vi.mock("../shell/Topbar.jsx", () => ({ TopbarActions: () => null }));
vi.mock("../lib/api.js", () => ({
  api: { applyChangeset: (body) => state.apply(body) },
  stream: async (_url, _body, onEvent) => state.events.forEach(onEvent),
}));

let root;
let host;
let Organize;

beforeEach(async () => {
  state.chats = [];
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
