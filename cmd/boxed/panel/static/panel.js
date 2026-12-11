// Copy buttons: hidden without JavaScript, where the command stays readable.
const copyButtons = (root) => {
  for (const b of root.querySelectorAll("button.copy")) {
    b.type = "button"; // in a form, it copies: it does not send the form
    b.hidden = false;
    b.addEventListener("click", async () => {
      // An icon keeps its icon and says it with a color.
      const icon = b.classList.contains("icon-button");
      const label = b.textContent;
      let ok = true;
      try {
        await navigator.clipboard.writeText(b.dataset.copy);
      } catch {
        ok = false;
      }
      if (icon) b.classList.add(ok ? "copied" : "failed");
      else b.textContent = ok ? "Copied" : "Copy failed";
      setTimeout(() => (icon ? b.classList.remove("copied", "failed") : (b.textContent = label)), 1500);
    });
  }
};

// The command of a form, as the fields change: the words of its fields
// with data-arg (a flag, or "" for a word of its own), unless empty or at
// their default, quoted as a shell wants them (as cmdLine in panel.go).
// Emoji only outside ASCII: ` and ^ are symbols too, which shells read.
const quote = (w) =>
  /^(?:[A-Za-z0-9._\/:=@%+-]|(?![\x00-\x7f])[\p{So}\p{Sk}\p{Mn}\u200D])+$/u.test(w) ? w : "'" + w.replaceAll("'", "'\\''") + "'";
for (const cmd of document.querySelectorAll(".cmd[data-cmd]")) {
  const form = cmd.closest("form");
  if (form.matches(".add-integration")) continue; // its own, below
  const line = cmd.querySelector("code").lastChild;
  const copy = cmd.querySelector(".copy");
  const update = () => {
    const words = [cmd.dataset.cmd];
    for (const f of form.querySelectorAll("[data-arg]")) {
      // As the server reads it: a comment's spaces are one space.
      const v = f.name === "comment" ? f.value.trim().replace(/\s+/g, " ") : f.value.trim();
      if (v === "" || v === f.dataset.default) continue;
      if (f.dataset.arg) words.push(f.dataset.arg);
      words.push(quote(v));
    }
    line.textContent = " " + words.join(" ");
    copy.dataset.copy = words.join(" ");
  };
  form.addEventListener("input", update);
  form.addEventListener("change", update);
}

// The form of a new integration: the service picked fills in what it can
// and shows only the fields it needs. Its secrets are "-" in the command,
// which asks for them (as addCommand in panel_integrations.go).
const addIntegration = document.querySelector("form.add-integration");
if (addIntegration) {
  const form = addIntegration;
  const $ = (s) => form.querySelector(s);
  const preset = $("#preset"), name = $("#ig-name"), target = $("#target"), header = $("#header");
  const secret = $("#secret"), token = $("#token"), readOnly = $("[name=read_only]");
  const cmd = $(".cmd[data-cmd]"), line = cmd.querySelector("code").lastChild, copy = cmd.querySelector(".copy");
  let last = preset.selectedOptions[0];
  const show = (what, on) => {
    for (const el of form.querySelectorAll(`[data-for="${what}"]`)) {
      el.hidden = !on;
      for (const f of el.querySelectorAll("input")) f.disabled = !on;
    }
  };
  const update = () => {
    const d = preset.selectedOptions[0].dataset;
    const words = [cmd.dataset.cmd, d.kind, quote(name.value.trim() || "NAME")];
    if (d.kind === "github") {
      words.push("--token", "-");
      if (readOnly.checked) words.push("--read-only");
    } else if (!d.webhook && (d.header || header.value.trim() || secret.value.trim())) {
      words.push("--target", quote(target.value.trim() || d.target || "URL"), "--header", "-");
    } else {
      words.push("--target", "-");
    }
    line.textContent = " " + words.join(" ");
    copy.dataset.copy = words.join(" ");
  };
  const pick = (changed) => {
    const o = preset.selectedOptions[0], d = o.dataset;
    if (changed) {
      // What the last service filled in gives way; what was typed stays,
      // but not a webhook's URL, its secret, which other services would show.
      if (!target.value || target.value === last.dataset.target || last.dataset.webhook) target.value = d.target;
      if (!header.value || header.value === last.dataset.header) header.value = d.header;
      if (!name.value || name.value === last.value) name.value = o.value === "http" ? "" : o.value;
      last = o;
    }
    target.placeholder = d.targetHint || "https://api.example.com/v1";
    secret.placeholder = token.placeholder = d.secretHint;
    $(".preset-help").textContent = d.help + " The name is how your VMs call it.";
    $(".prefix").textContent = d.prefix ? `(boxe puts "${d.prefix.trim()}" before it)` : "";
    $(".webhook-only").hidden = !d.webhook;
    const github = d.kind === "github";
    show("http", !github);
    show("github", github);
    show("key", !github && !d.webhook);
    update();
  };
  preset.addEventListener("change", () => pick(true));
  form.addEventListener("input", update);
  form.addEventListener("change", update);
  pick(false);
}

// Forms that ask before they do what cannot be undone.
for (const f of document.querySelectorAll("form[data-confirm]")) {
  f.addEventListener("submit", (e) => {
    if (!confirm(f.dataset.confirm)) e.preventDefault();
  });
}

// Emoji to pick from: they fill the field, which updates the command.
for (const picks of document.querySelectorAll(".emojis")) {
  const field = picks.closest("form").querySelector("input[name=emoji]");
  picks.hidden = false;
  picks.addEventListener("click", (e) => {
    const b = e.target.closest("button.pick");
    if (!b) return;
    field.value = b.dataset.emoji;
    field.dispatchEvent(new Event("input", { bubbles: true }));
  });
}

// The list of VMs: a filter (/ to type in it, Escape to clear it), what to
// show, how to sort and group. All of it in the address, so a reload or a
// link keeps it; the rows are the server's, only reordered and hidden.
const vmList = (() => {
  const bar = document.querySelector(".toolbar");
  const tbody = document.querySelector("table.vms tbody");
  if (!bar || !tbody) return () => {};
  bar.hidden = false;
  const filter = bar.querySelector("#filter");
  const sort = bar.querySelector("#sort");
  const group = bar.querySelector("#group");
  const chips = [...bar.querySelectorAll("[data-show]")];
  const none = document.querySelector(".none");
  const cols = document.querySelectorAll("table.vms thead th").length;
  const rows = [...tbody.querySelectorAll("tr[data-name]")];
  const defaults = { q: "", show: "all", sort: "name", group: group.dataset.default || "none" };
  const params = new URLSearchParams(location.search);
  const has = (select, v) => [...select.options].some((o) => o.value === v);
  let show = chips.some((c) => c.dataset.show === params.get("show")) ? params.get("show") : defaults.show;
  filter.value = params.get("q") || "";
  sort.value = has(sort, params.get("sort")) ? params.get("sort") : defaults.sort;
  group.value = has(group, params.get("group")) ? params.get("group") : defaults.group;

  const live = (row, what) => row.querySelector(`[data-live^="${what}-"]`);
  const state = (row) => live(row, "state")?.dataset.v || "";
  const num = (row, what) => Number(live(row, what)?.dataset.v) || 0;
  const tests = {
    all: () => true,
    mine: (r) => r.hasAttribute("data-own"),
    running: (r) => state(r) === "running",
    sleeping: (r) => state(r) === "sleeping",
    public: (r) => !!live(r, "public")?.querySelector(".public"),
  };
  const byName = (a, b) => a.dataset.name.localeCompare(b.dataset.name);
  const orders = {
    name: byName,
    created: (a, b) => b.dataset.created.localeCompare(a.dataset.created) || byName(a, b),
    cpu: (a, b) => num(b, "cpu") - num(a, "cpu") || byName(a, b),
    ram: (a, b) => num(b, "ram") - num(a, "ram") || byName(a, b),
    disk: (a, b) => num(b, "disk") - num(a, "disk") || byName(a, b),
  };
  const stateOrder = ["running", "sleeping", "stopped"];
  const groups = {
    none: () => [""],
    state: (r) => [state(r), stateOrder.indexOf(state(r)) < 0 ? 9 : stateOrder.indexOf(state(r))],
    // The member's own VMs first, then everyone else's by owner.
    owner: (r) => [r.hasAttribute("data-own") ? r.dataset.owner + " (you)" : r.dataset.owner, r.hasAttribute("data-own") ? 0 : 1],
  };

  const apply = () => {
    const words = filter.value.trim().toLowerCase().split(/\s+/).filter(Boolean);
    const matches = (r) => words.every((w) => r.dataset.search.includes(w));
    for (const c of chips) {
      c.setAttribute("aria-pressed", c.dataset.show === show);
      c.querySelector("span").textContent = rows.filter((r) => matches(r) && tests[c.dataset.show](r)).length;
    }
    const shown = rows.filter((r) => matches(r) && tests[show](r)).sort(orders[sort.value]);
    const key = groups[group.value];
    const parts = new Map();
    for (const r of shown) {
      const [label, rank = 0] = key(r);
      if (!parts.has(label)) parts.set(label, { label, rank, rows: [] });
      parts.get(label).rows.push(r);
    }
    const sorted = [...parts.values()].sort((a, b) => a.rank - b.rank || a.label.localeCompare(b.label));
    const out = [];
    for (const p of sorted) {
      if (group.value !== "none") {
        const tr = document.createElement("tr");
        tr.className = "group";
        const th = document.createElement("th");
        th.colSpan = cols;
        th.scope = "rowgroup";
        const n = document.createElement("span");
        n.textContent = p.rows.length;
        th.append(p.label || "-", " ", n);
        tr.append(th);
        out.push(tr);
      }
      out.push(...p.rows);
    }
    // The rows not shown stay, hidden, so they keep getting their state.
    for (const r of rows) r.hidden = !shown.includes(r);
    out.push(...rows.filter((r) => r.hidden));
    tbody.replaceChildren(...out);
    none.hidden = shown.length > 0;
    const now = new URLSearchParams(location.search);
    for (const [k, v] of Object.entries({ q: filter.value.trim(), show, sort: sort.value, group: group.value })) {
      if (v === defaults[k]) now.delete(k);
      else now.set(k, v);
    }
    const q = now.toString();
    history.replaceState(null, "", location.pathname + (q ? "?" + q : ""));
  };

  filter.addEventListener("input", apply);
  sort.addEventListener("change", apply);
  group.addEventListener("change", apply);
  bar.querySelector(".chips").addEventListener("click", (e) => {
    const c = e.target.closest("[data-show]");
    if (!c) return;
    show = c.dataset.show;
    apply();
  });
  none.querySelector("[data-reset]").addEventListener("click", () => {
    filter.value = "";
    show = "all";
    apply();
  });
  filter.addEventListener("keydown", (e) => {
    if (e.key === "Escape" && filter.value) {
      filter.value = "";
      apply();
    } else if (e.key === "Escape") filter.blur();
  });
  document.addEventListener("keydown", (e) => {
    if (e.key !== "/" || e.metaKey || e.ctrlKey || e.altKey) return;
    if (e.target.closest?.("input, select, textarea, [contenteditable]")) return;
    e.preventDefault();
    filter.focus();
    filter.select();
  });
  apply();
  return apply;
})();

// Charts: a hairline and the value at the pointer, at the same time in
// every chart of the group; arrow keys move it too.
const charts = (root) => {
  for (const group of root.querySelectorAll(".charts")) {
    const times = group.dataset.times.split(",");
    const charts = [...group.querySelectorAll(".chart")].map((chart) => {
      const plot = chart.querySelector(".plot");
      const cross = document.createElement("div");
      const tip = document.createElement("div");
      cross.className = "cross";
      tip.className = "tip";
      cross.hidden = tip.hidden = true;
      plot.append(cross, tip);
      plot.tabIndex = 0;
      return { chart, plot, cross, tip, values: chart.dataset.values.split("|") };
    });
    let at = -1;
    const show = (i) => {
      at = Math.max(0, Math.min(times.length - 1, i));
      const when = new Date(times[at] * 1000).toLocaleString([], { month: "short", day: "numeric", hour: "2-digit", minute: "2-digit" });
      for (const c of charts) {
        const x = ((at + 0.5) / times.length) * c.plot.clientWidth;
        c.cross.style.left = x + "px";
        const b = document.createElement("b");
        b.textContent = c.values[at] || "nothing";
        c.tip.replaceChildren(b, when);
        c.cross.hidden = c.tip.hidden = false;
        c.chart.classList.add("reading");
        const w = c.tip.offsetWidth;
        c.tip.style.left = Math.max(0, Math.min(c.plot.clientWidth - w, x - w / 2)) + "px";
      }
    };
    const hide = () => {
      for (const c of charts) {
        c.cross.hidden = c.tip.hidden = true;
        c.chart.classList.remove("reading");
      }
    };
    for (const c of charts) {
      c.plot.addEventListener("pointermove", (e) => {
        const r = c.plot.getBoundingClientRect();
        show(Math.floor(((e.clientX - r.left) / r.width) * times.length));
      });
      c.plot.addEventListener("pointerleave", hide);
      c.plot.addEventListener("blur", hide);
      c.plot.addEventListener("focus", () => show(at < 0 ? times.length - 1 : at));
      c.plot.addEventListener("keydown", (e) => {
        const step = { ArrowLeft: -1, ArrowRight: 1 }[e.key];
        if (step) {
          e.preventDefault();
          show(at + step);
        }
      });
    }
  }
};

copyButtons(document);
charts(document);

// The console opens at its end, where the latest lines are.
for (const pre of document.querySelectorAll("pre.console")) pre.scrollTop = pre.scrollHeight;

// Live pages (data-poll) read themselves again every 10 seconds, the
// console every 3 while it follows, and swap in the elements with data-live.
// One stays as it is while it is read: a chart under the pointer or the
// keyboard, a focused field or link, selected text. Polling waits while the
// tab is hidden, and stops for good when the page is no longer there as it
// was: logged out (a redirect to the login), the VM deleted, an error.
const poll = document.querySelector("[data-poll]");
const follow = document.querySelector("input[data-follow]");
if (follow) follow.closest("label").hidden = false;
const every = () => (follow?.checked ? 3000 : poll ? 10000 : 0);
let timer = 0, running = false, stopped = false;

const busy = (el) => {
  if (el.querySelector(".chart.reading")) return true;
  const f = document.activeElement;
  if (f && el.contains(f) && f.matches("input, select, textarea, button, a")) return true;
  const s = getSelection();
  return s && !s.isCollapsed && s.containsNode(el, true);
};

// The console gets its new text in place, which keeps its focus and scroll;
// it stays at the end if it was there.
const swap = (old, now) => {
  const pre = old.querySelector("pre.console");
  const text = now.querySelector("pre.console");
  if (pre && text) {
    const end = pre.scrollTop + pre.clientHeight >= pre.scrollHeight - 4;
    if (pre.textContent !== text.textContent) pre.textContent = text.textContent;
    if (end) pre.scrollTop = pre.scrollHeight;
    return;
  }
  old.replaceWith(now);
  copyButtons(now);
  charts(now);
  for (const p of now.querySelectorAll("pre.console")) p.scrollTop = p.scrollHeight;
};

const refresh = async () => {
  let res;
  try {
    res = await fetch(location.href, { redirect: "manual", cache: "no-store", headers: { Accept: "text/html" } });
  } catch {
    return true; // offline for a moment
  }
  if (res.type !== "basic" || res.status !== 200 || res.redirected) return false;
  const doc = new DOMParser().parseFromString(await res.text(), "text/html");
  const fresh = doc.querySelectorAll("[data-live]");
  if (!fresh.length) return false;
  for (const now of fresh) {
    const old = document.querySelector(`[data-live="${CSS.escape(now.dataset.live)}"]`);
    if (old && !busy(old)) swap(old, document.importNode(now, true));
  }
  vmList(); // states and usage changed: filter and sort again
  return true;
};

const schedule = () => {
  clearTimeout(timer);
  if (!stopped && !running && every() && !document.hidden) timer = setTimeout(tick, every());
};
const tick = async () => {
  if (running || stopped) return;
  clearTimeout(timer);
  running = true;
  if (!(await refresh())) {
    stopped = true;
    if (follow) {
      follow.checked = false;
      follow.disabled = true;
    }
  }
  running = false;
  schedule();
};
document.addEventListener("visibilitychange", () => (document.hidden ? clearTimeout(timer) : every() && tick()));
follow?.addEventListener("change", () => (follow.checked ? tick() : schedule()));
schedule();
