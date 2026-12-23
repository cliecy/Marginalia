import { describe, expect, it } from "vitest";
import { commitTitle } from "./format.js";
import { findNotes, notesOf } from "./quickOpen.js";

const file = (path, mtime = 0) => ({ type: "file", path, name: path.split("/").pop(), mtime });
const notes = notesOf([
  { type: "folder", path: "Knowledge", children: [file("Knowledge/PPO.md", 5), file("Knowledge/PPO 笔记.md", 9), file("Knowledge/GRPO 与 PPO.md", 3), file("Knowledge/图.png", 99)] },
  { type: "folder", path: "Chats", children: [file("Chats/昨天.md", 50)] },
  file("Policy Optimization.md", 7),
  file("index.md", 1),
]);
const paths = (query, current) => findNotes(notes, query, current).map((note) => note.path);

describe("findNotes", () => {
  it("puts the exact name first, then the start, then the middle, then letters in order", () => {
    expect(paths("ppo")).toEqual(["Knowledge/PPO.md", "Knowledge/PPO 笔记.md", "Knowledge/GRPO 与 PPO.md", "Policy Optimization.md"]);
  });
  it("finds words of the path in any order and letters in order", () => {
    expect(paths("笔记 know")).toEqual(["Knowledge/PPO 笔记.md"]);
    expect(paths("plopt")).toEqual(["Policy Optimization.md"]);
    expect(paths("没有这篇")).toEqual([]);
  });
  it("matches names whatever their Unicode form", () => {
    expect(findNotes(notesOf([file("Cafe\u0301.md")]), "café")).toHaveLength(1);
  });
  it("offers the notes changed last, without chats and the open note", () => {
    expect(paths("", "Policy Optimization.md")).toEqual(["Knowledge/PPO 笔记.md", "Knowledge/PPO.md", "Knowledge/GRPO 与 PPO.md", "index.md"]);
  });
});

describe("commitTitle", () => {
  it("says what a commit did", () => {
    expect(commitTitle("web: edit a/b c.md")).toBe("编辑");
    expect(commitTitle("web: keep a.md")).toBe("覆盖前的内容");
    expect(commitTitle("web: move a.md -> b.md")).toBe("移动");
    expect(commitTitle("web: restore a.md from 1a2b3c4")).toBe("恢复到 1a2b3c4");
    expect(commitTitle("ai: 整理 B")).toBe("AI：整理 B");
    expect(commitTitle("vault backup: 2026-12-01")).toBe("vault backup: 2026-12-01");
    expect(commitTitle("")).toBe("提交");
  });
});
