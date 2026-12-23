import { useEffect, useMemo, useRef, useState } from "react";
import { useApp } from "../app/AppContext.jsx";
import { parentFolder } from "../app/format.js";
import { findNotes, notesOf } from "../app/quickOpen.js";
import { Dialog } from "../ui/Dialog.jsx";
import Icon from "../ui/Icon.jsx";
import { isComposingKey } from "../ui/keys.js";

function Palette({ onClose }) {
  const ctx = useApp();
  const [query, setQuery] = useState("");
  const [index, setIndex] = useState(0);
  const input = useRef(null);
  const list = useRef(null);

  const notes = useMemo(() => notesOf(ctx.tree), [ctx.tree]);
  const current = ctx.route.view === "notes" ? ctx.route.path : null;
  const found = useMemo(() => findNotes(notes, query, current), [notes, query, current]);
  const q = query.trim();
  // The last row looks for the words inside the notes instead.
  const rows = q ? [...found, null] : found;
  const selected = Math.min(index, rows.length - 1);

  useEffect(() => input.current?.focus(), []);
  useEffect(() => {
    list.current?.querySelector(".sel")?.scrollIntoView?.({ block: "nearest" });
  }, [selected, rows.length]);

  const choose = (note) => {
    onClose();
    if (note) ctx.openNote(note.path);
    else ctx.focusSearch(q);
  };

  const onKeyDown = (event) => {
    if (isComposingKey(event) || !rows.length) return;
    if (event.key === "ArrowDown") setIndex((selected + 1) % rows.length);
    else if (event.key === "ArrowUp") setIndex((selected - 1 + rows.length) % rows.length);
    else if (event.key === "Enter") choose(rows[selected]);
    else return;
    event.preventDefault();
  };

  return (
    <div className="qo-body">
      <div className="pop-search">
        <Icon name="search" size={15} />
        <input
          ref={input}
          value={query}
          placeholder="打开笔记"
          aria-label="笔记名称"
          role="combobox"
          aria-expanded="true"
          aria-controls="qo-list"
          aria-activedescendant={rows.length ? `qo-${selected}` : undefined}
          autoComplete="off"
          spellCheck={false}
          onChange={(event) => (setQuery(event.target.value), setIndex(0))}
          onKeyDown={onKeyDown}
        />
      </div>
      <div className="pop-list qo-list">
        <ul id="qo-list" ref={list} role="listbox" aria-label="笔记">
          {rows.map((note, i) => (
            <li
              key={note ? note.path : "\u0000search"}
              id={`qo-${i}`}
              role="option"
              aria-selected={i === selected}
              className={i === selected ? "sel" : undefined}
              onMouseMove={() => i !== selected && setIndex(i)}
              onMouseDown={(event) => event.preventDefault()}
              onClick={() => choose(note)}
            >
              <Icon name={note ? "file-text" : "search"} size={15} />
              <span className="opt-words">
                <span className="opt-v">{note ? note.title : `在正文中搜索「${q}」`}</span>
                {note && <span className="opt-n">{parentFolder(note.path)}</span>}
              </span>
            </li>
          ))}
          {!rows.length && <li className="pop-none">还没有别的笔记</li>}
        </ul>
      </div>
    </div>
  );
}

/** Quick open (⌘P): type part of a note's name, press Enter. */
export default function QuickOpen() {
  const ctx = useApp();
  const close = () => ctx.setQuickOpen(false);
  return (
    <Dialog open={ctx.quickOpen} onClose={close} label="快速打开" width={560} flush className="qo">
      <Palette onClose={close} />
    </Dialog>
  );
}
