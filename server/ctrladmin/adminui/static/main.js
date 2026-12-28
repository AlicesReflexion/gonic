for (const input of document.querySelectorAll("input.auto-submit, select.auto-submit") || []) {
  input.onchange = (e) => e.target.form.submit();
}

// the progress of song relations
const relations = document.querySelector("#song-relations");
const updateRelations = async () => {
  if (!document.hidden) {
    try {
      const resp = await fetch(relations.dataset.url);
      if (resp.redirected) return; // to the login page
      if (resp.ok) relations.innerHTML = await resp.text();
    } catch {} // the server is restarting, or there is no network
  }
  setTimeout(updateRelations, 5000);
};
if (relations) setTimeout(updateRelations, 5000);
