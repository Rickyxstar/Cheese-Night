// Everything here is a convenience: the server enforces every rule, and the
// pages work without this file.
(() => {
  "use strict";
  const body = document.body;
  const { guest, phase, v, live } = body.dataset;
  navigator.serviceWorker?.register("/sw.js" + new URL(document.currentScript?.src ?? "", location).search).catch(() => {});
  if (!guest) return;

  // Half-finished scorecards stay on this phone, one per item per night.
  const prefix = `draft:${phase.split("/")[1]}:${guest}:`;
  const store = {
    get(k) { try { return JSON.parse(localStorage.getItem(prefix + k)); } catch { return null; } },
    set(k, d) { try { localStorage.setItem(prefix + k, JSON.stringify(d)); } catch { /* private browsing */ } },
    del(k) { try { localStorage.removeItem(prefix + k); } catch { /* private browsing */ } },
  };
  try {
    for (const k of Object.keys(localStorage)) if (k.startsWith("draft:") && !k.startsWith(prefix.slice(0, prefix.indexOf(":", 6) + 1))) localStorage.removeItem(k);
  } catch { /* private browsing */ }

  for (const el of document.querySelectorAll("[data-draft]")) {
    if (!store.get(el.dataset.draft)) continue;
    el.textContent = el.classList.contains("todo") ? "Finish it" : "Unsaved change";
    el.classList.add("todo");
  }

  const card = document.querySelector(".scorecard");
  if (card) {
    const item = card.dataset.item;
    const fields = ["appearance", "aroma", "taste", "mouthfeel"];
    const words = ["Not rated", "Poor", "Fair", "Good", "Great", "Superb"];
    const save = card.querySelector("button");
    const back = card.querySelector("[data-back]");
    const problem = card.querySelector(".problem");
    const read = () => Object.fromEntries([...fields, "note"].map((f) => [f, card.elements[f].value]));
    const saved = JSON.stringify(read());

    const draft = store.get(item);
    if (draft) {
      for (const f of fields) if (/^[1-5]$/.test(draft[f])) card.elements[f].value = draft[f];
      if (typeof draft.note === "string") card.elements.note.value = draft.note.slice(0, 140);
    }
    const update = () => {
      const now = read();
      const rated = fields.filter((f) => now[f]).length;
      card.querySelectorAll(".word").forEach((w, i) => { w.textContent = words[now[fields[i]] || 0]; });
      save.classList.toggle("off", rated < 4);
      save.textContent = rated < 4 ? save.dataset.wait : save.dataset.ready;
      back.textContent = rated && rated < 4 ? back.dataset.later : back.dataset.back;
      if (JSON.stringify(now) === saved) store.del(item); else store.set(item, now);
    };
    card.addEventListener("input", update);
    update();

    const say = (text) => { problem.textContent = text; problem.hidden = false; problem.scrollIntoView({ block: "nearest" }); };
    let busy = false;
    card.addEventListener("submit", async (e) => {
      e.preventDefault();
      if (busy) return;
      busy = true;
      problem.hidden = true;
      save.textContent = "Saving";
      try {
        const res = await fetch(card.action, {
          method: "POST", body: new URLSearchParams(new FormData(card)),
          headers: { Accept: "application/json" }, signal: AbortSignal.timeout(10000),
        });
        const answer = await res.json();
        if (res.ok && answer.saved) {
          store.del(item);
          location.assign("/");
          return;
        }
        say(answer.error || "That wasn't saved. Try again.");
      } catch {
        say("That wasn't saved, because the app couldn't be reached. Your ratings are still here, so try again.");
      }
      busy = false;
      update();
    });
  }

  // Stop a second tap on any other form.
  for (const form of document.querySelectorAll("form:not(.scorecard)")) {
    let sent = false;
    form.addEventListener("submit", (e) => { if (sent) e.preventDefault(); sent = true; });
    addEventListener("pageshow", () => { sent = false; });
  }

  // Follow along as the night moves on, and reconnect after a dropout.
  if (!live) return;
  const note = document.createElement("p");
  note.className = "offline";
  note.setAttribute("role", "status");
  note.textContent = "Can't reach the app. Trying again.";
  note.hidden = true;
  body.prepend(note);
  let misses = 0;
  const check = async () => {
    if (document.hidden) return;
    try {
      const res = await fetch("/state", { headers: { Accept: "application/json" }, signal: AbortSignal.timeout(8000) });
      if (res.status === 401) { location.assign("/"); return; }
      if (!res.ok) throw new Error(res.status);
      const now = await res.json();
      misses = 0;
      note.hidden = true;
      const typing = document.activeElement?.matches("input, select");
      if (now.phase !== phase) location.assign(location.pathname === "/host" ? "/host" : "/");
      else if (live === "all" && now.v !== v && !typing) location.reload();
    } catch {
      note.hidden = ++misses < 2;
    }
  };
  setInterval(check, 4000);
  document.addEventListener("visibilitychange", check);
  addEventListener("pageshow", (e) => { if (e.persisted) location.reload(); });
})();
