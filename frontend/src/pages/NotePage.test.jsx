// @vitest-environment jsdom
import { act } from "react";
import { createRoot } from "react-dom/client";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

globalThis.IS_REACT_ACT_ENVIRONMENT = true;

const state = vi.hoisted(() => ({
  editorProps: null,
  app: null,
  infoProps: null,
  dialogs: {},
  api: { note: vi.fn(), save: vi.fn(), restore: vi.fn() },
}));

vi.mock("./NotePage.css", () => ({}));
vi.mock("../app/AppContext.jsx", () => ({ useApp: () => state.app }));
vi.mock("../app/router.js", () => ({ navigate: vi.fn() }));
vi.mock("../lib/api.js", async (importOriginal) => {
  const actual = await importOriginal();
  return { ...actual, api: { ...actual.api, note: state.api.note, save: state.api.save, restore: state.api.restore } };
});

vi.mock("../components/Editor.jsx", async () => {
  const React = await import("react");
  return {
    default: React.forwardRef(function Editor(props, ref) {
      state.editorProps = props;
      React.useImperativeHandle(
        ref,
        () => ({
          getSelection: () => "",
          replaceSelection: () => {},
          insertAtCursor: () => {},
          replaceAll: () => {},
          gotoLine: () => {},
        }),
        [],
      );
      return React.createElement("div", { "data-testid": "editor" });
    }),
  };
});
vi.mock("../components/Preview.jsx", () => ({ default: () => null }));
vi.mock("../components/AIPanel.jsx", () => ({ default: () => null }));
vi.mock("../components/InfoPanel.jsx", () => ({
  default: (props) => {
    state.infoProps = props;
    return null;
  },
}));
vi.mock("../components/DiffView.jsx", () => ({ default: () => null }));
vi.mock("../components/Slides.jsx", () => ({ default: () => null }));
vi.mock("../shell/FileTree.jsx", () => ({ default: () => null }));
vi.mock("../shell/Topbar.jsx", async () => {
  const React = await import("react");
  return {
    TopbarActions: ({ children }) => React.createElement("div", { "data-testid": "topbar" }, children),
  };
});
vi.mock("../ui/Button.jsx", async () => {
  const React = await import("react");
  return {
    default: ({ children }) => React.createElement("button", null, children),
    IconButton: ({ label }) => React.createElement("button", { "aria-label": label }),
  };
});
vi.mock("../ui/CopyField.jsx", () => ({ copyText: vi.fn(() => Promise.resolve()) }));
vi.mock("../ui/Dialog.jsx", () => ({
  Dialog: (props) => {
    state.dialogs[props.title] = props;
    return null;
  },
  confirm: vi.fn(),
  prompt: vi.fn(),
}));
vi.mock("../ui/EmptyState.jsx", () => ({ default: () => null }));
vi.mock("../ui/Icon.jsx", () => ({ default: () => null }));
vi.mock("../ui/Popover.jsx", () => ({ MenuButton: () => null }));
vi.mock("../ui/Segmented.jsx", () => ({ default: () => null }));
vi.mock("../ui/Spinner.jsx", () => ({ default: () => null }));
vi.mock("../ui/Toast.jsx", () => ({ toast: { err: vi.fn(), ok: vi.fn(), warn: vi.fn() } }));

const { api, ApiError } = await import("../lib/api.js");
const { default: NotePage } = await import("./NotePage.jsx");

function deferred() {
  let resolve;
  let reject;
  const promise = new Promise((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

async function flush(rounds = 6) {
  for (let i = 0; i < rounds; i += 1) {
    await act(async () => {
      await Promise.resolve();
    });
  }
}

let container;
let root;

async function renderNote() {
  container = document.createElement("div");
  document.body.appendChild(container);
  root = createRoot(container);
  await act(async () => {
    root.render(<NotePage active />);
  });
  await flush();
  expect(state.editorProps?.value).toBe("A");
  expect(container.textContent).toContain("已保存");
}

async function edit(text) {
  await act(async () => {
    state.editorProps.onChange(text);
  });
}

/** Types B and lets its autosave timer fire; the PUT to the server is left pending. */
async function startSavingB() {
  const first = deferred();
  api.save.mockImplementationOnce(() => first.promise);
  await edit("B");
  await act(async () => {
    await vi.advanceTimersByTimeAsync(1200);
  });
  expect(api.save).toHaveBeenCalledTimes(1);
  expect(api.save).toHaveBeenLastCalledWith("note.md", "B", "e1", { keepalive: false });
  return first;
}

beforeEach(() => {
  vi.useFakeTimers();
  localStorage.clear();
  localStorage.setItem("mn.mode", JSON.stringify("edit"));
  state.editorProps = null;
  state.api.note.mockReset();
  state.api.save.mockReset();
  state.api.restore.mockReset();
  state.infoProps = null;
  state.dialogs = {};
  state.api.note.mockResolvedValue({ content: "A", etag: "e1" });
  state.app = {
    route: { view: "notes", path: "note.md", state: null },
    me: { assets_dir: "assets" },
    resolver: {},
    files: ["note.md"],
    events: { emit: vi.fn(), on: vi.fn(() => () => {}) },
    registerFlusher: vi.fn(),
    host: { native: false },
    openNote: vi.fn(),
    newNote: vi.fn(),
    focusSearch: vi.fn(),
    renamePath: vi.fn(),
    deletePath: vi.fn(),
    openInspector: vi.fn(),
    revealPath: vi.fn(),
    startOrganize: vi.fn(),
    clearPendingChat: vi.fn(),
    reloadInbox: vi.fn(),
    pendingChat: null,
    uploadFiles: vi.fn(),
    reloadTree: vi.fn(),
  };
});

afterEach(async () => {
  if (root) {
    await act(async () => {
      root.unmount();
    });
  }
  root = null;
  container = null;
  vi.useRealTimers();
  document.body.innerHTML = "";
});

describe("NotePage autosave", () => {
  it("writes the reverted content back once an in-flight save resolves", async () => {
    await renderNote();
    const savingB = await startSavingB();

    // While B is saving, the user undoes the edit back to A (which is what the
    // saved snapshot still says). That must not be mistaken for "already saved".
    await edit("A");
    expect(container.textContent).toContain("未保存");

    const savingA = deferred();
    api.save.mockImplementationOnce(() => savingA.promise);
    await act(async () => {
      savingB.resolve({ etag: "e2" });
    });
    await flush();

    // B landed on disk; the screen still has A, so a new save is scheduled.
    expect(container.textContent).toContain("未保存");
    expect(api.save).toHaveBeenCalledTimes(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(1200);
    });
    expect(api.save).toHaveBeenCalledTimes(2);
    expect(api.save).toHaveBeenLastCalledWith("note.md", "A", "e2", { keepalive: false });

    await act(async () => {
      savingA.resolve({ etag: "e3" });
    });
    await flush();
    expect(container.textContent).toContain("已保存");

    // No save storm or retry loop after everything settled.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(api.save).toHaveBeenCalledTimes(2);
  });

  it("queues the reverted write when the debounce expires before B resolves", async () => {
    await renderNote();
    const savingB = await startSavingB();

    await edit("A");
    // The debounce fires while B's request is still in flight: the save queues
    // behind it and reads the etag B returns instead of starting early.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1200);
    });
    expect(api.save).toHaveBeenCalledTimes(1);

    const savingA = deferred();
    api.save.mockImplementationOnce(() => savingA.promise);
    await act(async () => {
      savingB.resolve({ etag: "e2" });
    });
    await flush();

    expect(api.save).toHaveBeenCalledTimes(2);
    expect(api.save).toHaveBeenLastCalledWith("note.md", "A", "e2", { keepalive: false });

    await act(async () => {
      savingA.resolve({ etag: "e3" });
    });
    await flush();
    expect(container.textContent).toContain("已保存");

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(api.save).toHaveBeenCalledTimes(2);
  });

  it("does not write anything queued after a 409 conflict", async () => {
    await renderNote();
    const savingB = await startSavingB();

    await edit("A");
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1200);
    });

    await act(async () => {
      savingB.reject(new ApiError(409, "笔记在别处被修改过", "etag_mismatch"));
    });
    await flush();

    expect(container.textContent).toContain("有冲突");
    expect(api.save).toHaveBeenCalledTimes(1);

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(api.save).toHaveBeenCalledTimes(1);
    expect(container.textContent).toContain("有冲突");
  });

  it("flushes the reverted content on unload without duplicate writes", async () => {
    await renderNote();
    const savingB = await startSavingB();

    await edit("A");
    const before1 = new Event("beforeunload", { cancelable: true });
    window.dispatchEvent(before1);
    expect(before1.defaultPrevented).toBe(true);
    const before2 = new Event("beforeunload", { cancelable: true });
    window.dispatchEvent(before2);
    expect(before2.defaultPrevented).toBe(true);
    window.dispatchEvent(new Event("pagehide"));

    const savingA = deferred();
    api.save.mockImplementationOnce(() => savingA.promise);
    await act(async () => {
      savingB.resolve({ etag: "e2" });
    });
    await flush();

    // The queued flushes collapse into one keepalive write of A with B's etag.
    expect(api.save).toHaveBeenCalledTimes(2);
    expect(api.save).toHaveBeenLastCalledWith("note.md", "A", "e2", { keepalive: true });

    await act(async () => {
      savingA.resolve({ etag: "e3" });
    });
    await flush();
    expect(container.textContent).toContain("已保存");

    await act(async () => {
      await vi.advanceTimersByTimeAsync(10000);
    });
    expect(api.save).toHaveBeenCalledTimes(2);

    const settled = new Event("beforeunload", { cancelable: true });
    window.dispatchEvent(settled);
    expect(settled.defaultPrevented).toBe(false);
  });
});

/** Lets the regular look at the disk happen. */
async function outsideCheck() {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(10000);
  });
  await flush();
}

describe("NotePage and edits made elsewhere", () => {
  it("shows them while the note has no unsaved text", async () => {
    await renderNote();
    api.note.mockResolvedValue({ content: "from Obsidian", etag: "e2" });
    await outsideCheck();
    expect(state.editorProps.value).toBe("from Obsidian");

    // The next edit builds on that version.
    api.save.mockResolvedValue({ etag: "e3" });
    await edit("from Obsidian!");
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1200);
    });
    expect(api.save).toHaveBeenLastCalledWith("note.md", "from Obsidian!", "e2", { keepalive: false });
  });

  it("looks at once when the window gets the focus", async () => {
    await renderNote();
    api.note.mockResolvedValue({ content: "from Obsidian", etag: "e2" });
    await act(async () => {
      window.dispatchEvent(new Event("focus"));
    });
    await flush();
    expect(state.editorProps.value).toBe("from Obsidian");
  });

  it("keeps text typed while the disk version is being read", async () => {
    await renderNote();
    const reading = deferred();
    api.note.mockImplementationOnce(() => reading.promise);
    await act(async () => {
      window.dispatchEvent(new Event("focus"));
    });
    await edit("typed");
    await act(async () => {
      reading.resolve({ content: "from Obsidian", etag: "e2" });
    });
    await flush();
    expect(state.editorProps.value).toBe("typed");

    // It is saved against the version it was typed on, so the server reports the conflict.
    api.save.mockRejectedValue(new ApiError(409, "笔记在别处被修改过", "etag_mismatch"));
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1200);
    });
    await flush();
    expect(api.save).toHaveBeenLastCalledWith("note.md", "typed", "e1", { keepalive: false });
    expect(container.textContent).toContain("有冲突");
    await outsideCheck();
    expect(state.editorProps.value).toBe("typed");
  });

  it("does not fall back to a version read before a save finished", async () => {
    await renderNote();
    const reading = deferred();
    api.note.mockImplementationOnce(() => reading.promise);
    await act(async () => {
      window.dispatchEvent(new Event("focus"));
    });
    const savingB = await startSavingB();
    await act(async () => {
      savingB.resolve({ etag: "e2" });
    });
    await flush();
    await act(async () => {
      reading.resolve({ content: "A", etag: "e1" });
    });
    await flush();
    expect(state.editorProps.value).toBe("B");
  });
});

describe("NotePage restore", () => {
  const openHistory = async () => {
    localStorage.setItem("mn.right", JSON.stringify("history"));
    await renderNote();
  };
  const restore = async () => {
    await act(async () => {
      state.infoProps.onRestore("abcdef1234", "old");
    });
    const buttons = state.dialogs["恢复这个版本"].footer.props.children;
    await act(async () => {
      buttons[1].props.onClick();
    });
    await flush();
  };

  it("saves the current text first, then shows the restored version", async () => {
    await openHistory();
    await edit("unsaved");
    api.save.mockResolvedValue({ etag: "e2" });
    api.restore.mockImplementation(async () => {
      api.note.mockResolvedValue({ content: "old", etag: "e3" });
      return { path: "note.md", etag: "e3" };
    });
    await restore();
    expect(api.save).toHaveBeenLastCalledWith("note.md", "unsaved", "e1", { keepalive: false });
    expect(api.restore).toHaveBeenCalledWith("note.md", "abcdef1234", "e2");
    expect(state.editorProps.value).toBe("old");
    expect(container.textContent).toContain("已保存");
  });

  it("does not restore over text that could not be saved", async () => {
    await openHistory();
    await edit("unsaved");
    api.save.mockRejectedValue(new ApiError(500, "disk full"));
    await restore();
    expect(api.restore).not.toHaveBeenCalled();
    expect(state.editorProps.value).toBe("unsaved");
  });
});
