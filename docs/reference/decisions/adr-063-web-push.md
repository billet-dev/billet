# ADR-063: Web push when a workspace's agent finishes or waits for its owner

Accepted, 2026-12-14. Issue [#519](https://github.com/billet-dev/billet/issues/519). The draft was approved by billet-manager on the reference deployment's owner's behalf. The approval also amended it in three places, each said below where it applies: the VAPID key's custody, sign-out, and a bound of one push a minute.

## Context

#519's vision ends with the app sending web push "when the agent finishes or needs input", and its done-when is following a workspace to its pull request from a phone.

Until now a person learned either only with the workspace's page open:

- the page reads the workspace every 30 seconds;
- the agent's state on it is its guest's word, read on demand over the relay (`internal/guestagentstate`, #1324);
- that word is shown labelled the guest's and decides nothing but a scheduled run's own end (#1321).

Reaching a phone whose app is closed needs a push. In a browser that is the Web Push protocol:

- the browser's push service holds a subscription the page made with the deployment's public key (VAPID, RFC 8292);
- the control plane sends it a message encrypted for that subscription (RFC 8291), which the page's service worker shows as a notification.

On iOS it reaches only a web app added to the home screen (iOS 16.4 and later), which the app's installable manifest provides.

## Decision

**What is sent: two closed events about a workspace, to its owner.**

- The events are `finished` and `waiting`, the agent's hooks' own words (`guestagentstate`), each about one of the person's own workspaces.
- The payload is only what the worker uses: the workspace's id, the event word and GitHub's id for its owner, never the workspace's name nor anything the guest wrote. It is encrypted end to end, so the push service sees ciphertext and the endpoint's host.
- The notification's text is billet's and names nothing of the person's, not even the workspace's name: "A workspace's agent finished" or "is waiting for you". Clicking it opens the workspace's page, which says the rest to whoever may see it. A notification left on a shared browser therefore tells the next person nothing, whatever became of the browser's cleanup.
- **The cost (settled with billet-manager, 2026-12-15).** A person with several workspaces learns which one finished or waits only by opening the notification. Showing a name again would be a change with its own design for shared browsers, not a payload's member added back.
- Collaborators are not notified in this first step.

**Who decides is a notifier on the controller, reading the guest's word, which decides nothing else.**

- Every 30 seconds a loop on the controller alone reads the agent of each running workspace whose owner holds a subscription whose session stands, at most 1,000 a pass and 16 at once, each pass resuming where the last stopped. It starts only once the edge is serving and stops when the edge stops, so nothing is sent by an edge a person cannot reach to sign out.
- It reads through the same bounded, shared reader the workspace's page uses (`internal/app`'s agent reader, two-second answers, 64 reads at once).

The rule (`decidePush`) was sharpened at approval:

- **An unknown read changes nothing:** could-not-tell is never finished, whether the read failed or the guest said it could not read its own record.
- **The first read of a workspace on a compute, or by a controller process's own run of the notifier, is a baseline that pushes nothing, and keeps the last push's time.** So turning push on, subscribing a person's first device, starting a controller or resuming a workspace never pushes for an agent already finished.
- **The state observed is the agent's state and the time its hook recorded it.** So waiting, then working, then waiting is two waits, and so is a second wait recorded at another time.
- **A change into `finished` or `waiting` is owed.** Any other change clears what was owed, so the latest state wins.
- **At most one push a minute a workspace** (added at approval, so a flapping agent cannot buzz a phone repeatedly). One owed sooner waits for the minute, and is sent then only if it is still the latest state. The minute counts from the write that keeps the push, at the writer's time, not from the read before it. A push nobody would hear is not sent and spends no minute: no device of the owner's counts, or none a send could reach (its service no longer allowed, or its session with too little time left to send in).

A guest that lies can at worst notify its own owner falsely about its own workspace. That is the same trust the page's label already states, and nothing else reads it.

**What was observed is recorded first, so a failover pushes nothing twice.**

- One row a running workspace (`push_notified`) holds the compute it was observed on, the run that observed it, the last state and time observed, what is owed, and when it last pushed.
- What a push needs (the VAPID key and every device's subscription, opened) is prepared first, so a key service that cannot answer leaves the push owed rather than spent. Then the row is written under the controller's fence, and only while the workspace still runs on the compute it was read on. Only then is anything sent.
- A send whose answer was lost is not sent again: a duplicate on a phone costs more than a missed one, and the page still says it.
- The row goes when its workspace stops running or its owner holds no standing device. A person's first standing device makes their rows a baseline again, keeping the last push's time, so nothing owed before it subscribed reaches it.

**A subscription is the person's, sealed for them, and lives as long as the session that made it.**

- A device's endpoint and keys (`p256dh`, `auth`) are sealed together under the person's own data key in a new sealing domain, `push`, owned by GitHub's id for them ([ADR-043](adr-043-workspace-secrets.md)'s sealing, #1024). The seal is bound to the person and the row.
- One device is one row: its endpoint's hash is unique per person, so a device subscribing again replaces its keys rather than taking another place. A person holds at most 10.
- **One device is one person's at a time.** A device subscribed from another person's session drops the first person's row.
- **What a browser shows is its own session's person's.** A sign-in does not end the session whose cookie it replaces, so a browser that switched accounts without signing out may still be sent the first person's pushes until that session ends or expires. The app's service worker shows a push only once it has asked the edge who is signed in on that browser and found the push's owner. Otherwise, or when it cannot tell, it drops the push and nothing else: it never removes the subscription, which may already be the next person's, since a push queued for the first person can arrive after the browser was registered for another.
- **A browser is turned on by its person, and only by pressing Turn on.** The app never registers a subscription on its own, so a device turned off stays off. Turn on gives this browser's subscription to whoever presses it, which takes it from anyone it was given to before. The worker's owner check keeps anyone else's pushes from being shown meanwhile, and their wording keeps a leftover one from saying anything. An earlier draft of this PR had the app remember who turned a browser on and clean up on every account change. Review found race after race between tabs and people that client-side cleanup cannot win, so it was set aside for the wording. Ending a replaced session at sign-in was tried and set aside: it made a sign-in's GET a session's end, and a cookie cleared before the sign-in left nothing to end.
- **Sign-out (settled at approval).** A subscription records the session that made it, and is made only while that session stands for its owner, read in the write that keeps it. Every write that ends sessions drops their devices in the same write: a sign-out, a revocation, a person's or the deployment's sessions ended, an issuer's link removed or superseded. A subscription is sent to only while its session stands: not ended, not past its expiry, and still its owner's GitHub person. That is a GitHub sign-in's own id, or an issuer's link the edge still reads: a link with its login, of an issuer configured with `link_github`.
- **The ledger's word, not the edge's memory.** A session the edge cannot restore after a restart, or one an operator's change to an issuer's assertion keeps from being used, stands for push until it ends or expires: it is the same person's own device.
- Whether a device still stands is asked again just before each send, so one signed out during a pass is not sent to.
- Each pass removes the rest, and so does the edge's hourly retention whether or not push is still on. A sign-out, a revocation or an expiry ends that device's pushes, and its names stop reaching that device, with no other device's touched.
- A push service's 404 or 410 removes the subscription as it was sent, never one its device replaced since. A 403 does not, since a refused message or key is not a device that left.
- **No person-removal lifecycle.** billet has none, so a person's push data key is never shredded on its own. Their subscriptions go with their sessions.

**The deployment's VAPID key is sealed in the ledger (changed at approval).**

The draft kept its private half as a file under the identity directory, as the sealing key-encryption keys are. Doing that properly is a second copy of those keys' whole custody:

- an operator command under the identity exclusion;
- a fence on the controller's claim record;
- a place in the key archive;
- a standby that must refuse to mint a key of its own.

Instead, the scalar is sealed under the deployment's own data key in the `push` domain, the owner `deployment`, exactly as an application webhook's signing secrets are ([ADR-053](adr-053-application-events.md)):

- The ledger never holds it in the clear, and the key-encryption keys stay files.
- A standby or a restored controller has the same key whenever it can open the ledger, which it already needs those files for.
- A backup carries it with nothing new, and a key rotation re-wraps it as it does every data key.
- It is made once, by the first controller that needs it, the first writer winning (`push_vapid_keys`, one row).
- Its public half is kept beside it and served at `GET /api/v1/push/key`. A key opened whose public half is not the row's is refused.
- Replacing it would make every subscription unusable, so nothing replaces it. A rotation would be an operator's decision, not decided here.

**The control plane sends only to push services the operator allows.**

A subscription's endpoint is a URL the browser chose, so without a list the controller would send to any host a person names. An endpoint is refused at subscription unless it is https on `server.edge.push.services`, and checked again at every send. Its host must be ASCII DNS labels, never an address. It is spelled once, in lower case with no port and an empty path as the root, and that spelling is checked, signed for, sent to and kept.

- **The list's entries.** Each is an exact host, or `*.` and a domain for a service whose hosts vary by region below one domain.
- **The default.** The major browsers' services: Google's FCM, Mozilla's autopush, Apple's web push, and Windows' notification service under `*.notify.windows.com`. The hosts are taken from each service's documentation, so the list is the operator's to change. Two were measured delivering (see the measurement below): Mozilla's, and `jmt17.google.com`, where Playwright's build of open-source Chromium subscribed rather than at `fcm.googleapis.com`. Chromium's own source names that host Google's staging push endpoint, which a build Google has not keyed uses; it is in the default because a browser subscribing there would otherwise be refused.
- **The client.** Sending uses the client billet sends to every address someone else chose with (`alerts.NewClient`): bounded, refusing redirects, keeping no connection, and quoting nothing of the answer.
- **The protocol.** Encryption is RFC 8291's, held byte for byte to the RFC's own example (`internal/webpush`). VAPID is RFC 8292's: an ES256 token, signed as raw r and s, for the endpoint's origin, valid twelve hours. Its subject is `server.edge.push.subject`, a `mailto:` or an `https://` URL spelled as it is sent, or the edge's public URL where that is https.
- **What a push service holds.** A message is held for at most ten minutes and never past its session's expiry, counted as each device is sent to and less the ten seconds its send may take, which its own deadline bounds. So a device signed out hears at most what was sent before. It carries no `Topic`, which would show the workspace's id to the push service in the clear.

**The service worker serves pushes and nothing else.**

- The edge serves one service worker script from the embedded app, `/install/push-worker.js`, beside the app's manifest and served to anyone as the manifest is, since it holds nothing of a deployment or a person. Its scope is `/install/`, which holds no page, so it controls none of the app's pages.
- The app's policy is unchanged: its `script-src 'self'` admits a same-origin worker, measured in Chromium 159 on 2026-12-15, so the `worker-src 'self'` the draft planned is not needed.
- The worker runs under a policy of its own, `default-src 'none'; connect-src 'self'; img-src 'self'`, since a worker under the edge's baseline policy was refused its fetch of the session (measured the same day).
- It shows a push's notification, one a workspace replacing the last and alerting again, and opens its workspace's page.
- It caches nothing, so no authenticated page outlives a sign-out on the device.
- The app's account screen turns a browser on, lists the person's devices and turns each off; turning one off removes the control plane's row, and a browser holding a subscription with no row is sent nothing, its next Turn on keeping it. A sign-out is posted at once, never waiting on the browser, since the session's end drops its devices; once it is posted, ending the browser's subscription and closing its notifications is begun, as far as the page lives to do, and a sign-out not posted ends nothing. The device list names GitHub's id for the person whose it is, and the account screen shows the devices only where that is its session's person, and only once both are read again whenever the screen is shown, so one person's devices are never shown under another's name.

**The routes are a signed-in person's session alone.** A token, an application's key and an issuer's subject without a linked GitHub account are refused:

- `GET /api/v1/push/key`;
- `GET /api/v1/push/subscriptions`, the person's devices by their service's closed word, never their endpoints, with GitHub's id for the person whose they are;
- `POST /api/v1/push/subscriptions`, subscribe this device, taking the browser's serialised subscription as it is (its `expirationTime` taken and not read);
- `DELETE /api/v1/push/subscriptions/{id}`, only while the session asking still stands for its owner, read in the write.

**Off unless asked.** `server.edge.push.enabled` is false by default. With it off, the routes answer 501 and the notifier does not run.

**Measured across browsers, 2026-12-15.** The committed export was served through the edge's real handler, with its own policies (the app's for the page, the worker's for `/install/push-worker.js`), and only the session stubbed to say whose browser it is. Each browser came from Playwright 1.65.2's image, reaching the edge as `localhost` (a secure context) and the push services over the internet. The page registered the real worker and subscribed. Where the browser subscribed, billet's own sender (`internal/webpush`) then sent a push for owner 7 with the session saying 7, and another with it saying 8.

| Browser | Worker under its policy | Subscribe | Owner's push shown | Another's dropped |
|---|---|---|---|---|
| Firefox 159, headed | registered, no violation | at `updates.push.services.mozilla.com` | yes | yes |
| Chromium 159 (open-source build), headed | registered, no violation | at `jmt17.google.com` | yes | yes |
| WebKit 27.2 (WebKitGTK), headed or headless | registered, no violation | refused: a valid 65-byte key is "not a valid P-256 public key", as bytes or base64url | not measured: nothing subscribed, and the registration may not show notifications | not measured |

- **Every browser:** the worker registers from the export under its own policy, and the page's policy and the worker's report no violation. In Firefox and Chromium each push woke the worker, which asked `/api/v1/session` from the worker (`Sec-Fetch-Dest: empty`) before deciding.
- **Where a measurement does not apply:**
  - Playwright's Firefox ships with its push server switched off, so it was measured with `dom.push.serverURL` set back to Mozilla's own, as a person's Firefox has it.
  - Headless Firefox can show no notification at all (a control the page shows fails), so display was measured headed, under a virtual display, with Firefox's own alert window (`alerts.useSystemBackend` false) in a container with no desktop notification service.
  - A fresh Chromium context is incognito, where Chromium has no Push API, and headless Chromium has no push service, so Chromium was measured headed, in a profile of its own.
  - WebKit on Linux has no working Push API, and Safari's push service is Apple's, on Apple's platforms, so Safari is not measured here.
- **The finding:** Playwright's open-source Chromium subscribed at `jmt17.google.com`, which billet's default services did not name, so its devices were refused. The default now names it, and the device list words it as Google's service, "Chrome, Chromium or Android". A device a deployment allowed there before keeps the word `other` it was stored with until the browser turns notifications on again, which writes its row anew.

## Consequences

- **#519's done-when.** A phone with the app installed hears when an agent finishes or waits, which closes it with the app's installable manifest.
- **Reads.** The controller reads each subscribed owner's running workspaces' agents every 30 seconds: at most one relay stream a workspace each time, bounded and cached as the page's reads are. A deployment with 200 such workspaces makes about 7 reads a second.
- **Outbound traffic.** The controller sends new traffic to push services' hosts alone.
- **Guests.** A guest can make its own owner's phone buzz falsely, which is stated wherever the event is shown.
- **New at-rest material.** Subscriptions and the VAPID key, each sealed under a data key in the `push` domain.

## Alternatives considered

- **The page polling, as before:** reaches nobody whose page is closed, which is the whole case.
- **Email or Slack (`server.alerts`):** an operator's channel, not a person's, and nothing a person subscribed to.
- **The node pushing:** a node holds no person's credentials, and every node would need the push services' egress.
- **The guest pushing:** gives the guest a sending credential. Rejected outright.
- **Server-Sent Events to an open page:** no better than polling for a closed page.
- **Native notifications (APNs, FCM SDKs):** wait for the native builds, which #519 defers. The notifier's decision and its record stay the same, with a second sender.
- **The VAPID key as a file:** what the draft proposed; replaced at approval, as said above.

## Not decided here

- Notifying collaborators.
- A person's per-workspace mute.
- Quiet hours.
- Native apps' push.
- Rotating the VAPID key.
- Pushing for anything but the agent: a workspace stopped, a scheduled run ended, a golden built.
