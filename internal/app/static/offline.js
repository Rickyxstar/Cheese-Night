// Goes back to the page they wanted, or to the table if they were sending a form.
const page = /^\/(items\/\d+|mine|host|reveal|in)?$/.test(location.pathname) ? location.pathname + location.search : "/";
document.querySelector("a").href = page;
setInterval(async () => {
  try {
    if ((await fetch("/healthz", { cache: "no-store" })).ok) location.replace(page);
  } catch { /* still offline */ }
}, 2000);
