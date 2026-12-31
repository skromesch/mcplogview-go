// Conveniences only: every page works without this file.
"use strict";

const say = (english, hungarian) => (document.documentElement.lang === "hu" ? hungarian : english);

for (const button of document.querySelectorAll("button[data-copy]")) {
  const text = button.closest(".copy").querySelector("pre");
  const label = button.textContent;
  button.hidden = false;
  button.addEventListener("click", async () => {
    try {
      await navigator.clipboard.writeText(text.textContent);
      button.textContent = say("Copied", "Kimásolva");
      setTimeout(() => { button.textContent = label; }, 2000);
    } catch {
      // Browsers give the clipboard to https pages only: select it instead.
      getSelection().selectAllChildren(text);
      button.textContent = say("Selected", "Kijelölve");
    }
  });
}

// Lines of code break after any hyphen, also within an option such as --header.
// Words that fit into a line stay whole; the text itself is as before.
for (const code of document.querySelectorAll("pre.code")) {
  const parts = code.textContent.split(/(\s+)/);
  code.replaceChildren(...parts.map((part) => {
    if (!/-./.test(part)) return part;
    const word = document.createElement("span");
    word.className = "word";
    word.textContent = part;
    return word;
  }));
}

// The folder browser sends the form as it is to the address in data-browse. The
// answer is a list of buttons; a file goes into the field data-into.
for (const box of document.querySelectorAll("[data-browse]")) {
  const form = box.closest("form");
  const field = document.getElementById(box.dataset.into);
  const open = box.querySelector("button");
  const list = box.querySelector("[data-list]");
  const load = async (dir) => {
    const body = new URLSearchParams(new FormData(form));
    body.set("dir", dir);
    open.disabled = true;
    list.setAttribute("aria-busy", "true");
    list.textContent = say("Loading…", "Betöltés…");
    try {
      const answer = await fetch(box.dataset.browse, { method: "POST", body });
      const page = new DOMParser().parseFromString(await answer.text(), "text/html");
      const got = page.querySelector(".listing");
      // Anything else is an error page, for instance after the session ended.
      list.replaceChildren(got ?? page.querySelector(".notice, .detail p") ?? say("The folder cannot be loaded.", "A mappa nem tölthető be."));
    } catch {
      list.textContent = say("The hub cannot be reached. Try again.", "A hub nem érhető el. Próbáld újra.");
    }
    list.removeAttribute("aria-busy");
    open.disabled = false;
    list.focus();
  };
  box.hidden = false;
  open.addEventListener("click", () => load(""));
  list.addEventListener("click", (event) => {
    const button = event.target.closest("button");
    if (!button) return;
    if (button.dataset.file === undefined) {
      load(button.dataset.dir);
      return;
    }
    field.value = button.dataset.file;
    list.replaceChildren();
    field.focus();
  });
}

const matcher = (value) => {
  const words = value.toLowerCase().split(/\s+/);
  return (text) => words.every((word) => text.toLowerCase().includes(word));
};

// The filter of a list works as it is typed. It is in the address and in the
// links as when the form is sent, so the next page keeps it.
for (const form of document.querySelectorAll("form[data-filter]")) {
  const list = form.closest(".list");
  const input = form.elements.namedItem("q");
  const items = [...list.querySelectorAll(".item")];
  const none = list.querySelector("[data-none]");
  if (!input) continue;
  const path = (address) => new URL(address, location.href).pathname;
  const base = path(form.dataset.base ?? form.getAttribute("action"));
  // Links to the list itself, to what belongs to its items, and to items (data-keep).
  const own = (link) => link.closest("[data-keep]") || link.pathname === base || (base !== "/" && link.pathname.startsWith(base + "/"));
  const keep = (address) => {
    const url = new URL(address, location.href);
    if (input.value.trim()) url.searchParams.set("q", input.value.trim());
    else url.searchParams.delete("q");
    return url.pathname + url.search + url.hash;
  };
  input.addEventListener("input", () => {
    const fits = matcher(input.value);
    let found = 0;
    for (const item of items) {
      item.parentElement.hidden = !fits(item.dataset.text ?? item.textContent);
      if (!item.parentElement.hidden) found++;
    }
    for (const group of list.querySelectorAll(".group")) {
      const left = group.querySelectorAll("li:not([hidden])").length;
      const count = group.querySelector("[data-count]");
      group.hidden = left === 0 && input.value.trim() !== "";
      if (count) count.textContent = left;
    }
    if (none) none.hidden = found > 0;
    const same = [...document.querySelectorAll(".list-title a, .back a, .detail a, [data-keep] a")].filter(own);
    for (const link of [...items, ...same]) link.setAttribute("href", keep(link.getAttribute("href")));
    for (const stay of document.querySelectorAll(".detail form [name=stay]")) {
      let q = stay.form.elements.namedItem("q");
      if (!q) {
        q = document.createElement("input");
        q.type = "hidden";
        q.name = "q";
        stay.after(q);
      }
      q.value = input.value.trim();
    }
    // Not where the page is the answer to a form.
    if (location.pathname === path(form.getAttribute("action"))) history.replaceState(null, "", keep(location.href));
  });
}

// A list stays where it was scrolled to from page to page. It only moves when
// the selected item would be out of sight.
for (const box of document.querySelectorAll(".list-body")) {
  const key = "scroll:" + (box.closest(".list").querySelector("[data-base]")?.dataset.base ?? location.pathname);
  const on = box.querySelector(".on");
  try {
    box.scrollTop = Number(sessionStorage.getItem(key)) || 0;
    addEventListener("pagehide", () => {
      if (box.scrollHeight > box.clientHeight) sessionStorage.setItem(key, box.scrollTop);
    });
  } catch {
    // Without a storage each page begins at the selected item.
  }
  if (!on) continue;
  on.classList.remove("on"); // where it is without sticking
  const top = on.getBoundingClientRect().top - box.getBoundingClientRect().top;
  on.classList.add("on");
  if (top < 0 || top + on.clientHeight > box.clientHeight) box.scrollTop += top - (box.clientHeight - on.clientHeight) / 2;
}

for (const box of document.querySelectorAll("[data-rows]")) {
  const input = box.querySelector("input");
  const rows = [...document.querySelectorAll(box.dataset.rows)];
  box.hidden = rows.length < 2;
  input.addEventListener("input", () => {
    const fits = matcher(input.value);
    for (const row of rows) row.hidden = !fits(row.textContent);
  });
}
