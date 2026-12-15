// billet's push worker (#519, ADR-063): it shows a push about a workspace's coding agent only once the
// edge says the person signed in on this browser is the push's owner. Otherwise, or when it cannot tell,
// it drops the push and nothing else: it never removes the subscription, which may already be the next
// person's, since a push queued for one person can arrive after the browser was registered for another.
// It caches nothing and controls no page: its scope is /install/, which holds no page.
"use strict";

// The events a push may say, and how a notification words each: nothing of the person's, not even the
// workspace's name, so a notification left on a shared browser tells the next person nothing. Its workspace's
// page, which it opens, says the rest to whoever may see it.
var pushWords = { finished: "A workspace's agent finished", waiting: "A workspace's agent is waiting for you" };

// pushOf is a push's payload where it is one billet sends, null otherwise: a workspace's id, one of the events
// and the owner's GitHub id, and nothing else read.
function pushOf(data) {
  var p;
  try {
    p = data.json();
  } catch (e) {
    return null;
  }
  if (
    p === null ||
    typeof p !== "object" ||
    typeof p.workspace !== "string" ||
    !/^[0-9a-f]{32}$/.test(p.workspace) ||
    (p.event !== "finished" && p.event !== "waiting") ||
    typeof p.owner !== "number" ||
    !Number.isSafeInteger(p.owner) ||
    p.owner <= 0
  ) {
    return null;
  }

  return { workspace: p.workspace, event: p.event, owner: p.owner };
}

// signedIn is GitHub's id for the person signed in on this browser, as the edge says it, or 0 where it
// says none or cannot be asked.
async function signedIn(fetchFn) {
  try {
    var r = await fetchFn("/api/v1/session", { credentials: "same-origin", cache: "no-store" });
    if (!r.ok) {
      return 0;
    }
    var s = await r.json();
    var id = s === null || typeof s !== "object" ? 0 : s.github_id;

    return typeof id === "number" && Number.isSafeInteger(id) && id > 0 ? id : 0;
  } catch (e) {
    return 0;
  }
}

// onPush shows a push's notification where its owner is the person signed in here.
async function onPush(scope, fetchFn, data) {
  var p = data ? pushOf(data) : null;
  if (p === null) {
    return;
  }
  if ((await signedIn(fetchFn)) !== p.owner) {
    return;
  }

  await scope.registration.showNotification(pushWords[p.event], {
    body: "Open it in billet",
    tag: "workspace:" + p.workspace,
    // EACH EVENT ALERTS, though it replaces the one before for the same workspace.
    renotify: true,
    icon: "/install/icon-192.png",
    data: { workspace: p.workspace },
  });
}

// onClick opens the notification's workspace's page.
async function onClick(scope, notification) {
  notification.close();
  var ws = notification.data && notification.data.workspace;
  if (typeof ws !== "string" || !/^[0-9a-f]{32}$/.test(ws)) {
    return;
  }

  await scope.clients.openWindow("/workspaces/" + ws);
}

// pushWorker listens on scope, which is the worker's own global in a browser and a stand-in in a test.
function pushWorker(scope, fetchFn) {
  scope.addEventListener("push", function (event) {
    event.waitUntil(onPush(scope, fetchFn, event.data));
  });
  scope.addEventListener("notificationclick", function (event) {
    event.waitUntil(onClick(scope, event.notification));
  });
}

if (typeof ServiceWorkerGlobalScope !== "undefined" && self instanceof ServiceWorkerGlobalScope) {
  pushWorker(self, self.fetch.bind(self));
}

if (typeof module !== "undefined") {
  module.exports = { pushWorker: pushWorker, pushOf: pushOf };
}
