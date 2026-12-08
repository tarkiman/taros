// Deliberately caches nothing but the offline page: the app shell and the API
// always come from the server, so a self-update is never masked by a stale
// copy and no authenticated data is left on the phone.
const CACHE = 'taros-offline-v1'
const OFFLINE = '/offline.html'

self.addEventListener('install', (event) => {
  event.waitUntil(caches.open(CACHE).then((c) => c.add(OFFLINE)))
  self.skipWaiting()
})

self.addEventListener('activate', (event) => {
  event.waitUntil(
    caches.keys().then((keys) => Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k)))),
  )
  self.clients.claim()
})

self.addEventListener('fetch', (event) => {
  // Page navigations only; /api (including downloads and streams) is untouched.
  const { request } = event
  if (request.mode !== 'navigate' || new URL(request.url).pathname.startsWith('/api/')) return
  event.respondWith(fetch(request).catch(() => caches.match(OFFLINE)))
})
