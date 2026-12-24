// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const mocks = vi.hoisted(() => ({
  calls: [],
  saveChat: vi.fn(async () => ({ path: "Chats/2026-12-23.md", etag: "e1", meta: { title: "测试", status: "inbox" } })),
  prompts: vi.fn(async () => ({ prompts: [] })),
}));

vi.mock("../app/hooks.js", () => ({
  useModels: () => ({ models: ["group/default"], labels: {}, default: "group/default", loading: false, error: "" }),
}));

vi.mock("../lib/api.js", async (importOriginal) => {
  const actual = await importOriginal();
  return {
    ...actual,
    api: {
      ...actual.api,
      prompts: (...args) => mocks.prompts(...args),
      saveChat: (...args) => mocks.saveChat(...args),
      loadChat: vi.fn(),
      chats: vi.fn(async () => ({ chats: [] })),
      applyChangeset: vi.fn(),
    },
    stream: async (url, body, onEvent) => {
      mocks.calls.push({ url, body });
      onEvent({ delta: "好的" });
      onEvent({ done: true });
    },
  };
});

vi.mock("./Rich.jsx", () => ({ default: ({ html }) => <div dangerouslySetInnerHTML={{ __html: html }} /> }));

const { default: AIPanel } = await import("./AIPanel.jsx");

let root;
let container;
beforeEach(async () => {
  mocks.calls.length = 0;
  mocks.saveChat.mockClear();
  container = document.body.appendChild(document.createElement("div"));
  root = createRoot(container);
  await act(async () => root.render(<AIPanel config={{ ai_configured: true, default_model: "group/default" }} path="A.md" />));
});

afterEach(async () => {
  await act(async () => root.unmount());
  document.body.innerHTML = "";
});

const sendText = async (text) => {
  const textarea = container.querySelector("textarea.ai-input");
  await act(async () => {
    Object.getOwnPropertyDescriptor(HTMLTextAreaElement.prototype, "value").set.call(textarea, text);
    textarea.dispatchEvent(new Event("input", { bubbles: true }));
  });
  const form = container.querySelector("form.ai-composer");
  await act(async () => {
    form.dispatchEvent(new Event("submit", { bubbles: true, cancelable: true }));
  });
};

describe("AIPanel session_id", () => {
  it("keeps the same session_id across turns and note switches, and rotates on newChat", async () => {
    await sendText("第一轮问题");
    expect(mocks.calls).toHaveLength(1);
    const sid1 = mocks.calls[0].body.session_id;
    expect(typeof sid1).toBe("string");
    expect(sid1.length).toBeGreaterThan(0);

    // Switch open note prop while continuing the same conversation (and after persist saved Chats/...).
    await act(async () => root.render(<AIPanel config={{ ai_configured: true, default_model: "group/default" }} path="B.md" />));
    await sendText("第二轮问题");
    expect(mocks.calls).toHaveLength(2);
    expect(mocks.calls[1].body.session_id).toBe(sid1);
    expect(mocks.calls[1].body.path).toBe("B.md");

    // Start a brand-new conversation: session_id must rotate.
    const newBtn = container.querySelector('button[aria-label="新对话"]');
    await act(async () => newBtn.click());
    await sendText("新对话第一轮");
    expect(mocks.calls).toHaveLength(3);
    expect(mocks.calls[2].body.session_id).not.toBe(sid1);
  });
});
