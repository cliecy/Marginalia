import { noteTitle } from "./format.js";

const CHATS = "Chats/";
const MAX_RESULTS = 50;
const MAX_RECENT = 12;

const fold = (text) => text.normalize("NFC").toLowerCase();

/** The notes of a file tree: {path, title, mtime}. */
export function notesOf(tree) {
  return tree.flatMap((node) => {
    if (node.type === "folder") return notesOf(node.children || []);
    return /\.md$/i.test(node.path) ? [{ path: node.path, title: noteTitle(node.path), mtime: node.mtime || 0 }] : [];
  });
}

/** True when the characters of `q` appear in `text` in this order. */
function inOrder(text, q) {
  let from = 0;
  for (const char of q) {
    const at = text.indexOf(char, from);
    if (at < 0) return false;
    from = at + char.length;
  }
  return true;
}

/** How well a note matches: 0 is the exact name; null is no match. */
function rank(note, q, words) {
  const title = fold(note.title);
  if (title === q) return 0;
  if (title.startsWith(q)) return 1;
  if (title.includes(q)) return 2;
  const path = fold(note.path.replace(/\.md$/i, ""));
  if (words.every((word) => path.includes(word))) return 3;
  return inOrder(title, words.join("")) ? 4 : null;
}

/**
 * The notes to offer for what was typed, best first: by name, then by path,
 * then by letters in order. Nothing typed: the notes changed last, without
 * chats and the open note.
 */
export function findNotes(notes, query, current = null) {
  const q = fold(query.trim());
  if (!q) {
    return notes
      .filter((note) => note.path !== current && !note.path.startsWith(CHATS))
      .sort((a, b) => b.mtime - a.mtime)
      .slice(0, MAX_RECENT);
  }
  const words = q.split(/\s+/);
  return notes
    .map((note) => ({ note, score: rank(note, q, words) }))
    .filter((hit) => hit.score !== null)
    .sort((a, b) => a.score - b.score || a.note.title.length - b.note.title.length || b.note.mtime - a.note.mtime || (a.note.path < b.note.path ? -1 : 1))
    .slice(0, MAX_RESULTS)
    .map((hit) => hit.note);
}
