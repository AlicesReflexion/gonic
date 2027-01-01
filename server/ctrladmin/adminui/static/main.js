for (const input of document.querySelectorAll("input.auto-submit, select.auto-submit") || []) {
  input.onchange = (e) => e.target.form.submit();
}

// the progress of song relations and classical music
const keepUpToDate = (box) => {
  const update = async () => {
    if (!document.hidden) {
      try {
        const resp = await fetch(box.dataset.url);
        if (resp.redirected) return; // to the login page
        if (resp.ok) box.innerHTML = await resp.text();
      } catch {} // the server is restarting, or there is no network
    }
    setTimeout(update, 5000);
  };
  setTimeout(update, 5000);
};
document.querySelectorAll("#song-relations, #classical").forEach(keepUpToDate);

// picking from the lists of Rate Your Music. they are trees, but an entry can have several parents
const rymPicker = (picker) => {
  const [picked, search, list, json] = [".rym-picked", ".rym-search", ".rym-list", "script"].map((s) => picker.querySelector(s));
  const fromTemplate = (name) => picker.querySelector(`.rym-${name}-template`).content.firstElementChild.cloneNode(true);

  // "post rock" finds Post-Rock, and "musique concrete" finds Musique concrète
  const plain = (text) =>
    text.normalize("NFD").replace(/[\p{M}'’]/gu, "").replace(/&/g, " and ").replace(/[^\p{L}\p{N}]+/gu, " ").trim().toLowerCase();

  const byName = new Intl.Collator("en").compare;
  const entries = JSON.parse(json.textContent).sort((a, b) => byName(a.name, b.name));
  const byID = new Map(entries.map((entry) => [entry.id, entry]));
  for (const entry of entries) {
    entry.plain = plain(entry.name);
    entry.children = [];
  }
  for (const entry of entries) entry.parents.forEach((id) => byID.get(id).children.push(entry));

  const path = (entry) => (entry.parents.length ? path(byID.get(entry.parents[0])) + " › " : "") + entry.name;
  const pickedItem = (entry) => picked.querySelector(`[data-id="${entry.id}"]`);

  const showPicked = (entry) => {
    for (const button of list.querySelectorAll(`.rym-pick[data-id="${entry.id}"]`)) {
      button.ariaPressed = !!pickedItem(entry);
    }
  };
  const add = (entry) => {
    if (pickedItem(entry)) return;
    const item = fromTemplate("picked");
    item.dataset.id = item.querySelector("input").value = entry.id;
    item.querySelector("span").textContent = entry.name;
    picked.append(item);
    showPicked(entry);
  };
  const remove = (entry) => {
    pickedItem(entry).remove();
    showPicked(entry);
  };

  const row = (entry, withPath) => {
    const item = fromTemplate("row");
    const [expand, pick] = [".rym-expand", ".rym-pick"].map((s) => item.querySelector(s));
    pick.textContent = entry.name;
    pick.dataset.id = entry.id;
    pick.ariaPressed = !!pickedItem(entry);
    pick.onclick = () => (pickedItem(entry) ? remove(entry) : add(entry));
    if (withPath && entry.parents.length) {
      const parents = fromTemplate("parents");
      parents.textContent = entry.parents.map((id) => path(byID.get(id))).join(", ");
      item.append(parents);
    }
    if (entry.children.length) {
      expand.ariaLabel = `what is in ${entry.name}`;
      let children;
      expand.onclick = () => {
        if (!children) {
          children = fromTemplate("children");
          children.append(...entry.children.map((child) => row(child)));
          item.append(children);
          expand.ariaExpanded = true;
        } else {
          children.remove();
          children = undefined;
          expand.ariaExpanded = false;
        }
      };
    } else {
      expand.style.visibility = "hidden";
    }
    return item;
  };

  const maxFound = 100;
  const find = () => {
    const query = plain(search.value);
    if (!query) return [];
    const typed = search.value.trim().toLowerCase(); // as there is "Hardcore Punk", and "Hardcore [Punk]"
    const rank = ({ name, plain }) =>
      name.toLowerCase() === typed ? 0 : plain === query ? 1 : plain.startsWith(query) ? 2 : ` ${plain}`.includes(` ${query}`) ? 3 : 4;
    return entries.filter((entry) => entry.plain.includes(query)).sort((a, b) => rank(a) - rank(b));
  };
  const show = () => {
    const found = find();
    if (!search.value.trim()) {
      list.replaceChildren(...entries.filter((entry) => !entry.parents.length).map((entry) => row(entry)));
    } else {
      list.replaceChildren(...found.slice(0, maxFound).map((entry) => row(entry, true)));
      if (!found.length) list.append("nothing found");
      if (found.length > maxFound) list.append(`and ${found.length - maxFound} more`);
    }
    list.scrollTop = 0;
  };
  search.oninput = show;
  search.onkeydown = (e) => {
    if (e.key !== "Enter" || e.isComposing) return;
    e.preventDefault(); // it would save
    const [first] = find();
    if (!first) return;
    add(first);
    search.select(); // to type the next one
  };
  picked.onclick = (e) => {
    const item = e.target.closest("[data-id]");
    if (item) remove(byID.get(+item.dataset.id));
  };
  show();
};
document.querySelectorAll(".rym-picker").forEach(rymPicker);
