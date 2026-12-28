for (const input of document.querySelectorAll("input.auto-submit, select.auto-submit") || []) {
  input.onchange = (e) => e.target.form.submit();
}

// the progress of song relations
const relations = document.querySelector("#song-relations");
if (relations) {
  setInterval(async () => {
    if (document.hidden) return;
    const resp = await fetch(relations.dataset.url).catch(() => null);
    // a redirect goes to the login page
    if (resp?.ok && !resp.redirected) relations.innerHTML = await resp.text();
  }, 5000);
}
