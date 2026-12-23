// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const state = vi.hoisted(() => ({ app: null }));
vi.mock("../app/AppContext.jsx", async (importOriginal) => ({ ...(await importOriginal()), useApp: () => state.app }));

const { default: QuickOpen } = await import("./QuickOpen.jsx");

let root;
beforeEach(async () => {
  state.app = {
    quickOpen: true,
    setQuickOpen: vi.fn(),
    openNote: vi.fn(),
    focusSearch: vi.fn(),
    route: { view: "home" },
    tree: ["PPO.md", "GRPO.md", "index.md"].map((path, i) => ({ type: "file", path, mtime: i })),
  };
  root = createRoot(document.body.appendChild(document.createElement("div")));
  await act(async () => root.render(<QuickOpen />));
});
afterEach(async () => {
  await act(async () => root.unmount());
  document.body.innerHTML = "";
});

const field = () => document.querySelector("input");
const type = (text) =>
  act(async () => {
    Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, "value").set.call(field(), text);
    field().dispatchEvent(new Event("input", { bubbles: true }));
  });
const press = (key, init = {}) =>
  act(async () => {
    field().dispatchEvent(new KeyboardEvent("keydown", { key, bubbles: true, cancelable: true, ...init }));
  });

describe("QuickOpen", () => {
  it("opens the best match with Enter", async () => {
    expect(document.activeElement).toBe(field());
    await type("ppo");
    await press("Enter");
    expect(state.app.openNote).toHaveBeenCalledWith("PPO.md");
    expect(state.app.setQuickOpen).toHaveBeenCalledWith(false);
  });

  it("moves with the arrow keys and falls back to the full-text search", async () => {
    await type("po");
    await press("ArrowDown");
    await press("ArrowDown");
    await press("Enter");
    expect(state.app.focusSearch).toHaveBeenCalledWith("po");
    expect(state.app.openNote).not.toHaveBeenCalled();
  });

  it("searches the text when no name matches", async () => {
    await type("裁剪目标");
    await press("Enter");
    expect(state.app.focusSearch).toHaveBeenCalledWith("裁剪目标");
  });

  it("leaves Enter and Escape to an input method", async () => {
    await type("ppo");
    await press("Enter", { isComposing: true });
    await press("Escape", { isComposing: true });
    expect(state.app.openNote).not.toHaveBeenCalled();
    expect(state.app.setQuickOpen).not.toHaveBeenCalled();
    await press("Escape");
    expect(state.app.setQuickOpen).toHaveBeenCalledWith(false);
  });
});
