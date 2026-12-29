setInterval(async () => {
  try {
    if ((await fetch("/healthz", { cache: "no-store" })).ok) location.replace("/");
  } catch { /* still offline */ }
}, 2000);
