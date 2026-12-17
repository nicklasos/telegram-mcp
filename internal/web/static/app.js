// Small progressive enhancements. Every page works without this file.
"use strict";

// Ask before submitting forms marked data-confirm.
document.addEventListener("submit", (e) => {
  const msg = e.target.dataset && e.target.dataset.confirm;
  if (msg && !window.confirm(msg)) e.preventDefault();
});

// Link page: reload when the login moves on (QR refreshed, code needed...).
const poll = document.querySelector("[data-poll-version]");
if (poll) {
  const version = poll.dataset.pollVersion;
  setInterval(async () => {
    try {
      const res = await fetch("/link/state", { credentials: "same-origin" });
      if (!res.ok) return;
      const st = await res.json();
      if (String(st.version) !== version) location.reload();
    } catch (_) { /* try again next tick */ }
  }, 1500);
}

// Chats page: search, kind filter, counters.
const form = document.getElementById("chats");
if (form) {
  const rows = Array.from(form.querySelectorAll("tbody tr[data-kind]"));
  const filter = document.getElementById("filter");
  const kind = document.getElementById("kind");
  const onlySelected = document.getElementById("only-selected");
  const count = document.getElementById("selected-count");

  const box = (row) => row.querySelector('input[type="checkbox"]');
  const visible = () => rows.filter((r) => !r.hidden);

  const update = () => {
    const q = filter.value.trim().toLowerCase();
    for (const row of rows) {
      const show =
        (!q || row.dataset.text.toLowerCase().includes(q)) &&
        (!kind.value || row.dataset.kind === kind.value) &&
        (!onlySelected.checked || box(row).checked);
      row.hidden = !show;
    }
    count.textContent = rows.filter((r) => box(r).checked).length;
  };

  filter.addEventListener("input", update);
  kind.addEventListener("change", update);
  onlySelected.addEventListener("change", update);
  form.addEventListener("change", (e) => {
    if (e.target.name === "chat") count.textContent = rows.filter((r) => box(r).checked).length;
  });
  document.getElementById("select-visible").addEventListener("click", () => {
    visible().forEach((r) => (box(r).checked = true));
    update();
  });
  document.getElementById("clear-visible").addEventListener("click", () => {
    visible().forEach((r) => (box(r).checked = false));
    update();
  });
}

// Copy buttons: data-copy names the input whose value to copy.
document.addEventListener("click", async (e) => {
  const btn = e.target.closest && e.target.closest("[data-copy]");
  if (!btn) return;
  const input = document.getElementById(btn.dataset.copy);
  if (!input) return;
  input.select();
  try {
    await navigator.clipboard.writeText(input.value);
  } catch (_) {
    document.execCommand("copy");
  }
  const label = btn.textContent;
  btn.textContent = "Copied";
  setTimeout(() => { btn.textContent = label; }, 1500);
});
