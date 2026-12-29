// Shows a page that reconnects by itself when the app can't be reached, in
// place of the browser's error. It never stores anything about the night.
const version = new URL(location).searchParams.get("v");
const files = ["offline.html", "app.css", "offline.js"].map((f) => `/static/${f}?v=${version}`);
self.addEventListener("install", (e) => {
  self.skipWaiting();
  e.waitUntil(caches.open(version).then((c) => c.addAll(files)));
});
self.addEventListener("activate", (e) => {
  e.waitUntil(caches.keys().then((ks) => Promise.all(ks.filter((k) => k !== version).map((k) => caches.delete(k)))).then(() => clients.claim()));
});
self.addEventListener("fetch", (e) => {
  const { pathname } = new URL(e.request.url);
  if (e.request.mode === "navigate") e.respondWith(fetch(e.request).catch(() => caches.match(files[0])));
  else if (/^\/static\/(app\.css|offline\.js)$/.test(pathname)) e.respondWith(fetch(e.request).catch(() => caches.match(e.request, { ignoreSearch: true })));
});
