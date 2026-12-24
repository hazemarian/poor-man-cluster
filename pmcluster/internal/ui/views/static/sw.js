/*
 * pmcluster console service worker.
 *
 * Scope: /web/ (the operator console). The reverse proxy and the daemon API
 * are outside it, so this worker never sits in front of cluster traffic.
 *
 * What it caches: only the console's own static assets, which are already
 * content-addressed (/web/static/<file>?v=<hash>) and immutable. That makes
 * cache-first safe and gives an installed console its CSS/JS/fonts offline.
 *
 * What it never caches: HTML pages and API responses. A page can carry one
 * operator's data and a response can carry a live cluster state; keeping
 * either on disk outlives the session and leaks between accounts on a shared
 * machine. Navigations stay network-only and fall back to a small offline
 * document when the connection is gone.
 */
const CACHE = 'pmcluster-static-v1';
const MAX_ENTRIES = 120;

const OFFLINE_EN = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>pmcluster — offline</title><style>
:root{color-scheme:dark}body{margin:0;min-height:100vh;display:grid;place-items:center;background:#101514;color:#ecf2ed;font:15px/1.55 ui-sans-serif,system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:34ch;padding:32px;text-align:center}.mark{width:56px;height:56px;margin:0 auto 22px;display:grid;place-items:center;border-radius:16px;background:#161922}
h1{font-size:20px;margin:0 0 8px}p{margin:0 0 24px;color:#b5c4b9}button{min-height:42px;padding:0 18px;border:0;border-radius:12px;background:#84d6a1;color:#10221a;font:inherit;font-weight:600;cursor:pointer}
</style></head><body><main>
<div class="mark"><svg width="30" height="30" viewBox="0 0 40 40" aria-hidden="true"><path d="M20 9 L31 29 H9 Z" fill="none" stroke="#4a5163" stroke-width="2" stroke-linejoin="round"/><path d="M20 9 L31 29 H9 Z" fill="none" stroke="#9aa5ff" stroke-width="2.4" stroke-linecap="round"/><g fill="#e8ebf3"><circle cx="20" cy="9" r="3.6"/><circle cx="31" cy="29" r="3.6"/><circle cx="9" cy="29" r="3.6"/></g></svg></div>
<h1>You are offline</h1><p>The console needs a connection to the cluster. Reconnect and try again.</p>
<button onclick="location.reload()">Reload</button>
</main></body></html>`;

const OFFLINE_AR = `<!doctype html>
<html lang="ar" dir="rtl"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>pmcluster — بلا اتصال</title><style>
:root{color-scheme:dark}body{margin:0;min-height:100vh;display:grid;place-items:center;background:#101514;color:#ecf2ed;font:15px/1.55 ui-sans-serif,system-ui,-apple-system,"Segoe UI",sans-serif}
main{max-width:34ch;padding:32px;text-align:center}.mark{width:56px;height:56px;margin:0 auto 22px;display:grid;place-items:center;border-radius:16px;background:#161922}
h1{font-size:20px;margin:0 0 8px}p{margin:0 0 24px;color:#b5c4b9}button{min-height:42px;padding:0 18px;border:0;border-radius:12px;background:#84d6a1;color:#10221a;font:inherit;font-weight:600;cursor:pointer}
</style></head><body><main>
<div class="mark"><svg width="30" height="30" viewBox="0 0 40 40" aria-hidden="true"><path d="M20 9 L31 29 H9 Z" fill="none" stroke="#4a5163" stroke-width="2" stroke-linejoin="round"/><path d="M20 9 L31 29 H9 Z" fill="none" stroke="#9aa5ff" stroke-width="2.4" stroke-linecap="round"/><g fill="#e8ebf3"><circle cx="20" cy="9" r="3.6"/><circle cx="31" cy="29" r="3.6"/><circle cx="9" cy="29" r="3.6"/></g></svg></div>
<h1>لا يوجد اتصال</h1><p>تحتاج لوحة التحكم إلى اتصال بالعنقود. أعد الاتصال ثم حاول مجددًا.</p>
<button onclick="location.reload()">إعادة المحاولة</button>
</main></body></html>`;

function offlineResponse() {
  const lang = (self.navigator && self.navigator.language ? self.navigator.language : 'en').toLowerCase();
  const body = lang.startsWith('ar') ? OFFLINE_AR : OFFLINE_EN;
  return new Response(body, {
    status: 200,
    headers: { 'Content-Type': 'text/html; charset=utf-8', 'Cache-Control': 'no-store' },
  });
}

async function trim(cache) {
  const keys = await cache.keys();
  if (keys.length <= MAX_ENTRIES) return;
  await Promise.all(keys.slice(0, keys.length - MAX_ENTRIES).map((k) => cache.delete(k)));
}

async function cacheFirst(request) {
  const cache = await caches.open(CACHE);
  const hit = await cache.match(request);
  // Versioned assets are immutable, so a hit can be final. An unversioned
  // asset (manifest icons, anything a template missed) keeps its URL across a
  // deploy, so ask the network and fall back to the cached copy offline.
  const versioned = new URL(request.url).searchParams.has('v');
  if (hit && versioned) return hit;
  try {
    const res = await fetch(request);
    if (res && res.ok && res.type === 'basic') {
      const copy = res.clone();
      cache.put(request, copy).then(() => trim(cache)).catch(() => {});
    }
    return res;
  } catch (err) {
    if (hit) return hit;
    throw err;
  }
}

self.addEventListener('install', (event) => {
  // The assets are versioned and fetched by the page; nothing to precache.
  event.waitUntil(self.skipWaiting());
});

self.addEventListener('activate', (event) => {
  event.waitUntil((async () => {
    const keys = await caches.keys();
    await Promise.all(keys.filter((k) => k.startsWith('pmcluster-') && k !== CACHE).map((k) => caches.delete(k)));
    await self.clients.claim();
  })());
});

self.addEventListener('fetch', (event) => {
  const req = event.request;
  if (req.method !== 'GET') return;
  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;

  // Static assets only. HTML and API responses are deliberately not cached.
  if (url.pathname.startsWith('/web/static/')) {
    event.respondWith(cacheFirst(req));
    return;
  }
  if (req.mode === 'navigate') {
    event.respondWith(fetch(req).catch(() => offlineResponse()));
  }
});
