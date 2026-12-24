/*
 * Registers the console as an installable PWA.
 *
 * The service worker lives at /web/sw.js and is scoped to the console only.
 * Registration needs a secure context: HTTPS in the cluster, or localhost for
 * a developer running the edge on their own machine. Plain-HTTP LAN origins
 * skip it silently instead of logging a broken promise.
 */
(function () {
  if (!('serviceWorker' in navigator)) return;
  var host = location.hostname;
  var secure = location.protocol === 'https:' || host === 'localhost' || host === '127.0.0.1' || host === '[::1]';
  if (!secure) return;
  window.addEventListener('load', function () {
    navigator.serviceWorker.register('/web/sw.js', {
      scope: '/web/',
      updateViaCache: 'none'
    }).catch(function () {
      /* The console works without it; never let registration break the page. */
    });
  });
})();
