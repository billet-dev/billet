# The browser engine in the guest

What a real Google Chrome did in a guest-like container, measured on 2026-12-01 for [ADR-042](../decisions/adr-042-browser-engine.md) and #1021, and what the engine's real tests prove on every run of them.

## Where it ran

The shared Linux test host (Ubuntu 24.04, kernel 7.0, 16 vCPU, 32 GiB), in `ubuntu:24.04` containers carrying Google Chrome 158.0.8127.88 (`google-chrome-stable` from Google's repository), `xvfb`, `fonts-dejavu-core`, `sqlite3` and a `billet-browser` system account. Chrome's sandbox needs namespaces Docker's default seccomp and AppArmor profiles refuse ("Failed to move to new namespace ... Operation not permitted", the zygote exiting 82), so the containers ran with both unconfined, the nearest a container comes to a guest. billet's guest kernel is built with `CONFIG_USER_NS`, `CONFIG_PID_NS` and `CONFIG_NET_NS`. **Not measured: Chrome in a real Firecracker guest.** That waits for #976's launch path, and #1022 measures it.

## What Chrome did

| Question | Answer |
|---|---|
| Does Chrome accept `--remote-debugging-pipe` and `--remote-debugging-port=0` at once? | yes: CDP on the pipe and `DevToolsActivePort` naming the port and the browser's path |
| Is the DevTools port loopback only? | a connection to it from the container's own non-loopback address was refused |
| What does it answer a foreign `Host`? | `500 Host header is specified and is not an IP address or localhost` |
| What does `/json/version` name? | `ws://127.0.0.1:<port>/devtools/browser/<id>`, the loopback port |
| What product does `Browser.getVersion` report headless? | `Chrome/158.0.8127.88`, as headful; only the user agent says `HeadlessChrome/158.0.0.0` |
| The headful user agent | `Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/158.0.0.0 Safari/537.36` |
| `navigator.webdriver` | `true` under either debugging switch |
| Is `about:blank` a secure context? | no: `deviceMemory` and `userAgentData` are undefined there, and defined on `http://127.0.0.1:<port>/` |
| How narrow a window does Chrome make? | 500 CSS pixels: asked for 360, headful and headless |
| A headful window as large as its Xvfb screen | one device pixel smaller each way (1920x1080 became 1919x1079) at scale 1, and the same rounded away at 1.25; headless was exact. So a headful window is held to less than its screen, and a compact device's display has a margin round its window |
| A compact page by `Emulation.setDeviceMetricsOverride` and `setTouchEmulationEnabled` | the viewport, screen and scale asked for, `maxTouchPoints` 5, `ontouchstart`, `pointer: coarse` |
| A frame of another site, 300 by 30 CSS pixels, in a compact page at scale 2.625 (Chrome 159, 2026-12-29) | 114 by 11 to the page in it, which is laid out in that, and a tap landed beside what it was on. [Chromium's regression from 159 on](https://issuetracker.google.com/issues/590532657), its fix not merged; 300 by 30 with the page at scale 1. On a desktop's page the frame is right: 1280 by 800 at 1 and 1.5, 500 by 960 at 2, and at 1.25, taps, clicks and typing landing in fields at its top and its bottom |
| The live view of a compact page of 412 by 800, at scale 1 and at 2.625, with 2 processors (2026-12-29) | the same: a picture of 412 by 800, a tap on it in about 30 ms, 51 to 57 pictures a second while something was dragged or scrolled |
| The same with Chrome itself started at 2.625, which makes the frames right | a picture of 989 by 1920, a tap on it in 149 ms and 7 pictures a second, and no faster when asked for a picture of 412 by 800, so Chrome stays at 1 |
| Timezone and languages | `TZ` sets Intl's zone; `--lang` and `--accept-lang=de-DE,de,en` give `navigator.languages` `[de-DE, de, en]` and `Accept-Language: de-DE,de;q=0.9,en;q=0.8` |
| Regions without their language | `navigator.languages` is the list as given, and the header adds each base after its last region: `en-US,fr-FR` is sent as `en-US,en;q=0.9,fr-FR;q=0.8,fr;q=0.7`, and `en-US,en-GB` as `en-US,en-GB;q=0.9,en;q=0.8` |
| The WebGL renderer under SwiftShader | `ANGLE (Google, Vulkan 1.3.0 (SwiftShader Device (Subzero) (0x0000C0DE)), SwiftShader driver)` |
| `deviceMemory` on a 32 GiB host | 32 |
| Xvfb without `/tmp/.X11-unix` writable | it listens on an abstract socket |
| A screencast on headful Xvfb | 30 JPEG frames in three seconds of a page repainting every 100 ms |
| A binding exposed to an isolated world | no `Runtime.bindingCalled` without `Runtime.enable`; one with it. So the focused field is polled from an isolated world the engine makes, never by a binding |
| Focus events in a window without the display's focus (no window manager) | none reached an isolated world's listener; `document.activeElement` was the focused field |

## What a sign-in leaves in a profile

After signing in to a site on `127.0.0.1`, storing local storage, IndexedDB and a service worker with a CacheStorage entry, and submitting a password form and an address form: the cookies, `TransportSecurity` and `Network Persistent State` are directly under `Default/` on Linux (not under `Default/Network/`); local storage is `Default/Local Storage/leveldb/`; IndexedDB is `Default/IndexedDB/<origin>.indexeddb.leveldb/`; service workers are `Default/Service Worker/{Database,ScriptCache,CacheStorage}/`. Cookies were encrypted `v10`, the basic store's key.

| Without the policy | With it |
|---|---|
| Web Data's `autofill` table held 8 rows: every typed value, the username among them | 0 |
| Web Data's `addresses` table held 0 rows | 0 |
| Login Data's `logins` held 0 rows: Chrome saves a password only when a person accepts its prompt, so this row proves nothing alone | 0 |

| Restored into a new container from only the allowlisted files | Result |
|---|---|
| A cookie with an expiry | signed in, without `Local State` |
| A cookie with none | dropped at the start, as on any restart; kept with `RestoreOnStartup` set to 1, from only `Cookies` and `Preferences` |
| Local storage and IndexedDB | back |
| `sessionStorage` | not back: it belongs to a tab, and restoring its files does not reopen one |
| A service worker without `ScriptCache`, its script's address answering 404 | its registration was dropped |
| A service worker with `ScriptCache`, the same | it ran and controlled its page |
| CacheStorage | empty, as it was not saved |

## What the real tests prove

`internal/guestbrowser/realchrome_test.go`, run in that container as root with `BILLET_TEST_CHROME=/opt/google/chrome/chrome`, all passing on 2026-12-01:

- **The identity is what a page reads.** Headful desktop (scale 1.25), headless desktop, headful compact (scale 2.625, five touch points), and two identities of regions alone (`en-US, fr-FR` and `en-US, en-GB`) each start, are verified by the engine's own page, and then read the same values on the test's own page, whose server was sent the header the engine expects. A launch with a CPU count the guest has not is stopped and refused on `cpus`, and leaves nothing running.
- **A stale stop.** A stop naming a launch already stopped, with a save or without, answers `not_running` while a newer launch runs on and answers.
- **CDP, a screencast and input over the engine's ports.** The node's half starts the engine over its control port; a raw WebSocket through the proxy is answered `Browser.getVersion`; a viewer is sent JPEG frames and the focused field (`input`, `email`, `email`, `username`); text sent on the input port is in the field and text sent on the view port is not; the engine's log does not contain it; the node's half stops it.
- **A pack.** After a sign-in, a password offer and an address offer whose answer the site recorded, Login Data's `logins` and Web Data's `autofill` and `addresses` hold no rows, read before the pack is made; the pack, 29 KB of 34 entries, holds only allowlisted files and no Login Data or Web Data; a second save answers the same pack; and a new engine restores it, signed in with both cookies, local storage and IndexedDB back.
- **On another host.** The same pack, written to a file by one container and restored by a second with another host name, is signed in with its stores back.

The engine's other tests run on every platform in CI, and its vsock listener's on the shared host's loopback transport (`vsock_loopback`).

The pack's listing:

```
Default/
Default/Cookies
Default/IndexedDB/
Default/IndexedDB/http_127.0.0.1_18090.indexeddb.leveldb/
Default/IndexedDB/http_127.0.0.1_18090.indexeddb.leveldb/000003.log
Default/IndexedDB/http_127.0.0.1_18090.indexeddb.leveldb/CURRENT
Default/IndexedDB/http_127.0.0.1_18090.indexeddb.leveldb/MANIFEST-000001
Default/Local Storage/
Default/Local Storage/leveldb/
Default/Local Storage/leveldb/000003.log
Default/Local Storage/leveldb/CURRENT
Default/Local Storage/leveldb/MANIFEST-000001
Default/Network Persistent State
Default/Preferences
Default/Service Worker/
Default/Service Worker/Database/
Default/Service Worker/Database/000003.log
Default/Service Worker/Database/CURRENT
Default/Service Worker/Database/MANIFEST-000001
Default/Service Worker/ScriptCache/
Default/Service Worker/ScriptCache/2cc80dabc69f58b6_0
Default/Service Worker/ScriptCache/2cc80dabc69f58b6_1
Default/Service Worker/ScriptCache/4cb013792b196a35_0
Default/Service Worker/ScriptCache/ba23d8ecda68de77_0
Default/Service Worker/ScriptCache/ba23d8ecda68de77_1
Default/Service Worker/ScriptCache/f1cdccba37924bda_0
Default/Service Worker/ScriptCache/index
Default/Service Worker/ScriptCache/index-dir/
Default/Service Worker/ScriptCache/index-dir/the-real-index
Default/Session Storage/
Default/Session Storage/000003.log
Default/Session Storage/CURRENT
Default/Session Storage/MANIFEST-000001
Default/TransportSecurity
```

## A frame of the old document read after a commit

Whether a live view's frame that shows the document before a main-frame commit, read after the commit, can be told from the new document's by Chrome's own clocks, measured on 2026-12-16 for #2155 on the shared Linux test host. Google Chrome 159.0.8154.107 (`google-chrome-stable`, the channel the guest image's completion installs, not a pinned match of an image's), headful under Xvfb in an `ubuntu:24.04` container with `--no-sandbox`, not in a guest; one page attached over `--remote-debugging-pipe` with `Page.enable`, `Page.setLifecycleEventsEnabled`, `Network.enable` and a JPEG screencast at the engine's quality 70, acknowledged frame by frame; navigated 300 times, each `Page.navigate` followed by 250 ms, between two local pages on one origin, each animating a box over a background of its own colour, one run on a quiet host. Each frame's page was read from its pixels, so what a frame showed is known whatever its clocks say, but not when it was captured. Both pages share one origin, so Chrome's paint holding, which keeps showing the old page after a same-origin commit until the new one paints, could produce frames of the old page captured after the commit; the probe cannot tell those from frames captured before it. The probe read Chrome through the engine's own CDP reader with its list of events widened (the engine's reader drops every event it does not act on, lifecycle events among them), and was a throwaway test, never committed.

| Question | Answer |
|---|---|
| Is a frame showing the old document read after a commit? | Yes: after 65 of the 300 commits (22%), one frame read after the commit's `Page.frameNavigated` still showed the old page, and each was the first frame read after it; never more than one a commit. 4316 frames read after a commit showed the new page. Each was stamped 7.9 to 17.8 ms after its own navigation's request, with navigations about 250 ms apart, so none is the next navigation's page arriving early. |
| Do Chrome's network events give one clock on two scales? | Yes: each document request's `wallTime` minus its `timestamp` (MonotonicTime) held within 0.023 ms of the first over the run, and each was read 0.05 to 0.59 ms after its own `wallTime`, so `wallTime` agrees with the host's wall clock to within about half a millisecond. |
| Does Chrome say when a commit was? | Through lifecycle events, which the engine's reader drops: `Page.lifecycleEvent` `init` arrived once for each of the 300 navigations and was taken as the commit's time; the run's one `commit` was not a navigation's (`DOMContentLoaded` and `load` each came 301 times, the 301st for the blank page the target opened on), so the probe never saw a navigation's `commit`. `init`'s `timestamp` is on the network events' MonotonicTime, and the main frame's `Page.frameNavigated` was read 0.18 to 2.27 ms after it on the wall clock (when the lifecycle event itself arrived was not recorded). `Page.frameNavigated` carries no time. |
| Is a frame's `metadata.timestamp` on that wall clock? | No: of 4382 frames, half were read at least 6.0 ms before their own timestamp, 95% at least 2.9 ms before it and the earliest 7.8 ms before it, the latest read 16.7 ms after it; so the timestamp is not the frame's capture on that clock: it is at least 7.8 ms later than some frames' reads, whether as a clock offset or as a later instant, and Chrome does not report which or by how much. |
| Would comparing a frame's timestamp with the commit's time tell them apart? | No: every frame showing the old page read after a commit was stamped 2.35 to 13.4 ms after the commit by its own timestamp, so "stamped before the commit" catches none of the 65. Frames showing the new page were stamped 16.4 ms or more after it, so a threshold near 15 ms would have separated all of them in this run; the request's `wallTime` (old 7.9 to 17.8 ms, new 20.7 ms or more) and the response's time (old 5.0 to 16.0, new 19.1 or more) separated them by the same 3 ms or so, so the gap is in when frames follow a navigation, not something the commit's time adds; and it is one run on a quiet host, between a timestamp of unknown meaning and the commit's, which nothing Chrome says fixes. |

In this probe of two animating pages, about one navigation in five showed the old page for one frame labelled the new document's, the first read after the commit; how often depends on the page, since a screencast sends frames only when the page changes. Since no clock tells it apart, the engine holds the first frame read after each commit of the cast page instead ([ADR-042](../decisions/adr-042-browser-engine.md)): it is shown and takes no input, the next frame read is stamped a document of its own so input aimed at the held frame never lands, and a held frame no second follows takes input 50 ms after its document's first paint is read (2 s after it was read, if no first paint is), #2191's release, which replaced a fixed 100 ms after a slow first paint was found to defeat it (below).

What that costs, measured in the same container on the same day, 300 navigations each:

| Pages | What the hold does | Measured |
|---|---|---|
| Two animating pages | The held frame is replaced by the next, which takes input. | Every commit was followed by more than one frame. The next frame came 13 to 36 ms after a held frame that showed the old page (51 commits), and 7.8 to 16 ms after one that showed the new page (249), so in four commits of five the new document's first frame takes no input for one frame's time. |
| Two static pages | The one frame takes input 50 ms after its document's first paint is read. | Every commit was followed by exactly one frame, always of the new page: none showed the old page. The frame and the first paint were read within 9 ms of each other, either first, so it takes input about 50 to 60 ms after it is read. |

The new document's `firstPaint` lifecycle event does not tell a frame of one page from the other by which side of it the frame is read (every frame of the old page was read before it, and so were 295 frames of the new page on animating pages and 256 of the 300 on static pages), but it says when the new page has painted, which is what releases a held frame.

### A slow first paint (#2191)

The hold first released a frame no second followed 100 ms after it was read, three times the longest gap above, on pages that paint at once. Measured on 2026-12-16 in the same container with each new page carrying a stylesheet its server answered 300 ms late, so its first paint came that much after its commit, 150 navigations each:

| Pages | Frames of the old page read after a commit | Released by a 100 ms bound | Measured |
|---|---|---|---|
| Two animating pages, one origin | 22, each the first after its commit | 22 | The next frame came 308 to 335 ms after it. |
| Two animating pages, two origins | 40 (39 in a second run), each the first | 40 (39) | The next frame came 308 to 351 ms after it; in the second run the new document's `firstPaint` was read 304 to 340 ms after it, never before it, and the next frame 6.3 ms before to 3.9 ms after that paint. |
| Two static pages, one origin and two | none | none | Exactly one frame after each commit, of the new page, read 6.4 ms before to 8.4 ms after the first paint. |

So a fixed bound released every held frame of the old page a slow first paint left without a successor, the case the hold is for. Released by the new document's first paint plus 50 ms instead, a held frame of the old page is replaced by the new page's first frame, which came within 7 ms of that paint in the two-origin run, long before its margin; and a static page's one frame takes input at about the same time as before. Only the paint of the document the commit named counts (its loader: in every run of 2026-12-16, each main-frame commit's `frame.loaderId` named a `firstPaint` with the same `loaderId`, 300 of 300 and 150 of 150 a case), so a late paint of a document a quick second commit replaced releases nothing; and a document restored from the back-forward cache, which has painted and says no first paint again, is taken as painted, its held frame waiting the margin alone, a case this probe did not run. Enabling lifecycle events is best-effort: a page whose first paint is never said (they could not be enabled, or none was sent, as for a blank document) takes input at the 2 s cap, so a frame of the old page a paint slower than that leaves could still take input; that is not measured. Two more are not measured: a page committed while another is cast and then cast is taken as a cast started, its first frame not held, though it could show content from before its commit; and on a page that sends one frame, a press sent within the hold is dropped while its release, sent after, lands.

## A passkey request in a live view

What a page's request for a passkey does to a person's input, and what stops it, measured on 2026-12-22 for #2452 on the shared Linux test host: Google Chrome 159.0.8154.112, headful under Xvfb in an `ubuntu:24.04` container with its sandbox on, one new profile a case, on `http://localhost` (a secure context, so WebAuthn is offered). Each request was made by a click over CDP; a click, text and a key were then sent to the page.

| The page's request | Chrome as it was | With the engine's switch |
|---|---|---|
| `credentials.get`, with or without known credentials | Chrome's own "Use your security key" dialog over a dimmed page; the click, the text and the key reached nothing; no answer | `NotAllowedError` in 5 to 13 ms, the input reached the page |
| `credentials.create` | the same dialog, the same loss | `NotAllowedError` in 13 ms, the input reached the page |
| either, in an iframe of another origin its page allows | the same | `NotAllowedError` in 4 to 8 ms, the input reached the page |
| `get` in a tab the page opened, and in a page whose CDP connection had closed | the same | `NotAllowedError` in 3 to 5 ms, the input reached the page |
| `get` with `mediation: "conditional"` (offered in a field's autofill) | no dialog, the input reached the page, the request left waiting | `NotAllowedError` in 9 ms, the input reached the page |

The switch is `--enable-features=WebAuthenticationFilter:json/…`, Chrome's own filter of WebAuthn requests (`device/fido/filter.cc`), told to block every site and both operations. Chrome judges it before it opens a dialog or asks any authenticator, so a passkey is neither made nor used. It ignores a filter it cannot parse and then opens the dialog as before (a first try with a list for `operation` did), which is why a real test holds it.

**What a page can tell.** `PublicKeyCredential`, its methods, `getClientCapabilities()`, `isUserVerifyingPlatformAuthenticatorAvailable()` (false) and `isConditionalMediationAvailable()` (true) read the same with the switch as without it, and the error is the one a person's Cancel gives. Two things differ: the refusal comes in milliseconds, sooner than a person could press Cancel, and a conditional request is refused where Chrome otherwise leaves it waiting. The filter has no way to leave a conditional request out.

**The engine's own check, with the switch and without it.** An image's validation asks the engine whether its Chrome refuses, and a real test asks the same of a Chrome whose switch is overridden, as one that no longer knew it would ignore it (same host, day and Chrome, headful and headless). With the switch, creating a passkey and signing in with one were each told `NotAllowedError`. Without it, each was still waiting after 2 seconds, was aborted, and was the same when asked again; the page received a click after each abort, so an abort closes Chrome's dialog. A page asked behind another tab was told nothing the check believes, in either Chrome: it says it has no focus, since Chrome refuses a page without the focus by the same error. The real image test's validation passed in 1.8 to 2.2 seconds with the check in it; with the switch taken out of the engine it failed, naming `Chrome/159.0.8154.112`.

Two ways that were not taken: `WebAuthn.enable` with `enableUI: false` over CDP kept the dialog away only while its connection lived and left the request unanswered 4 seconds later, and did not free a page whose dialog was already open; a virtual authenticator would answer, and could make a passkey that dies with the browser. An application that adds a virtual authenticator over CDP is refused by the filter too, by Chrome's source; this was not measured.

## What else takes a page's input

Which of Chrome's own windows take the clicks and keys meant for the page, measured on 2026-12-22 for #2452 through the engine itself (same host and Chrome as above, headful). Each request was made from a click; 2.5 seconds later the page was sent a click and a key.

| The page asked for | The page's input | With the change |
|---|---|---|
| `alert`, `confirm`, `prompt`, before-unload | lost, and its script stopped | shown and answered in 0.1 to 0.4 s |
| `print()` | lost | returns at once (`PrintingEnabled` false) |
| `getDisplayMedia` | lost | `NotAllowedError` at once (`ScreenCaptureAllowed` false) |
| HTTP sign-in, of the page or a frame | lost | asked in the live view (below) |
| HTTP sign-in, of a `fetch`, an XHR or an image | lost | not changed |
| FedCM in its active mode | lost | chosen in the live view (below) |
| A payment sheet (Google Pay) | lost | `NotSupportedError` at once (below) |
| A link to another app (`zoommtg:`) | lost | nothing opens for a common app; not changed for others (below) |
| A link to mail (`mailto:`) | kept, and a program started | nothing opens or starts (below) |
| Location, notifications, clipboard, MIDI, window management, fonts, Bluetooth, idle detection, a file or folder chooser, passive FedCM, one-time codes | kept, the request waiting | passive FedCM chosen in the live view; the others not changed |
| Camera, USB, HID, serial | kept, answered at once with no device | not changed |

**The page's focus does not tell them apart.** `document.hasFocus()` turned false for the HTTP sign-ins, FedCM, the payment sheet and the other-app link, and also for the location and notification prompts and passive FedCM, which take no input. After a click one of the four took, it was often true again, with the click never delivered (after an HTTP sign-in of the page or a frame, FedCM, the payment sheet and the other-app link; not after a `fetch`'s sign-in). A file chooser, a `select`, a date or color picker and Bluetooth left it true. So the live view warns only when focus was lost and a press sent was not seen.

**Links to other apps, measured on 2026-12-22** ([#2496](https://github.com/billet-dev/billet/issues/2496)). A click on `mailto:` opened no window and left the page its input, and Chrome started a program for it inside the session's own guest, outside the engine's control, which ended with the session. With a `PATH` that finds no program, the same click started nothing. `zoommtg:` opened Chrome's window and took the page's input; with it named in the policy `AutoLaunchProtocolsFromOrigins` for every origin, and the same `PATH`, there was no window and the page took the next click. Chrome's policy has no word for every scheme, and one not named still asks. In a session held to a list of allowed hosts, whose URL filter blocks everything else, a `tel:` or `zoommtg:` link put an error page in place of the page; the filter now allows the same schemes, and the page stays. Not measured: a profile in which a site had already been accepted as the one to open mail links, which Chrome would open as a page.

**Accounts (FedCM), measured on 2026-12-22** on the same Chrome, in both modes, against a provider of the test's own:

- **Every client is told.** `FedCm.enable` on a page's session brings `FedCm.dialogShown` with the accounts, and each client is given a dialog id of its own. The first `selectAccount` is taken, every client is then told the dialog closed, and a later answer is refused. Enabling it with the dialog already open brings it too.
- **`selectAccount`** gives the site its token and the page its input back. `dismissDialog` tells the site `NetworkError`; with `triggerCooldown` the site's next passive request was not shown and its next active one was.
- **A provider that refuses the account** opens a second window (`Error`), which takes the page's input as well, until `clickDialogButton` answers it. The site is then told `IdentityCredentialError`.
- **Signed out at the provider**, an active request opened the provider's sign-in page as an ordinary page. A passive one opened a window (`ConfirmIdpLogin`) that takes no input.
- **A frame of another site is told of on its own session alone**, and its window takes the whole page's input. So the engine attaches a page's frames of another site, without holding them.

**Payments, measured the same day.** With Chrome's `WebPaymentsJustInTimePaymentApp` turned off, a payment by Google Pay and by a payment app of the test's own was refused at once with `NotSupportedError`, `PaymentRequest` was still there, and the page took the next click. `canMakePayment` for Google Pay then answers false, where it answered true. A site that had already installed a payment app of its own in the profile was not measured.

What was tried and not taken:

- **`AuthSchemes` without `basic`** closes the HTTP sign-in window and shows the site's 401 page, and takes HTTP sign-in from an application that answers it over CDP: `Fetch.authRequired` is then never sent.
- **`Fetch.enable` with a pattern no request matches** leaves the window; with `*` there is no window, and every request of the page waits on the engine. Taking documents alone was then measured, and is what the engine does (below).
- **`URLBlocklist` of every scheme but the web's** closes the other-app window, and puts an error page in place of the page the link was on.
- **`FedCm.enable` and dismissing its dialog** gives the page its input back and tells the site `NetworkError`, which would break the button that asked.
- **Turning off `WebPayments`** closes the payment sheet and takes `PaymentRequest` from the page, which a site can see. Turning off `ServiceWorkerPaymentApps` left the sheet open and `canMakePayment` never answered. The Blink switch `PaymentRequest` changed nothing, and the policy `PaymentMethodQueryEnabled` did not either.

**A page that printed in a headless Chrome makes no PDF afterwards.** `Page.printToPDF` is refused (code -32000) on a page whose script called `print()`, with no policy set at all. The printing policy changes no other PDF, in either mode.

**HTTP sign-ins, measured on 2026-12-22** on the same host and Chrome, each in both modes unless said:

- **Chrome alone does not hold a page's own navigation.** It finished at once, with status 401, an empty error page and its load event, and the window opened over it. A frame's never loaded. A headless Chrome did the same.
- **`Fetch.enable` with `handleAuthRequests` for documents alone** opens no window for a page's or a frame's sign-in, and pauses each document once: none of a page's 20 fetches was paused. With fetches and XHRs taken too, all 20 were. `CancelAuth` shows the site's own 401 page. A refused password is challenged again under the same request id.
- **One client is told of a challenge.** Between sessions on a page it is the one whose session is the oldest, whichever enabled `Fetch` first; one that takes requests and not sign-ins does not count. A session on the browser itself is told before any on a page, and would take every sign-in from an application, so the engine uses one on each page.
- **Joining again** (attach, enable, detach the older) took 1 to 3 ms. Ten in a second, with 20 fetches at a time and one streaming, failed none of them, and the page loaded as many as without.
- **What a page's session is not told of:** the first document of a page opened by `Target.createTarget` with an address, though that of one opened by a click is, and a frame already on another site, which is a target of its own.
- **Going back to a page** still restores it from Chrome's back-forward cache with the engine's session on it. Chrome empties that cache by itself (`CacheFlushed`): a page left for 2 seconds just after a launch was restored in 4 of 4 launches, and one left for 3, 5 or 8 seconds in none of 12, the same with no session of the engine's.
- **A reload that names a document** was refused 85 µs after its commit was read ("the page already navigated"), and is taken a moment later.

A client certificate prompt was not reached: with the test server's certificate errors ignored, the page loaded with none asked for.

## The image gate on a real root

`check_browser_engine`, as `check-guest-image.sh` carries it, was run on 2026-12-01 against a copy of an `ubuntu:24.04` root with `systemd`, `systemd-resolved` and `udev` installed, the build's unit and account, its masks (`getty@tty1`, `serial-getty@ttyS0`, `systemd-resolved-monitor` linked to `/dev/null`) and the gate's own minimal `/dev`, as root in a container on the shared host. It passed. Ubuntu's package also masks `systemd-gpt-auto-generator` with a link to `/dev/null` in `/etc/systemd/system-generators`, and no link under `/etc/systemd`, `/usr/lib/systemd`, `/etc/udev` or `/usr/lib/udev` led into `/run`, `/tmp`, `/var/tmp`, `/proc`, `/sys` or `/dev` but to `/dev/null`. The gate as it stood one review round earlier, which judged every name a link resolves through without excepting `/dev/null`, a character device every account may write, refused the same root: every image the build publishes would have failed it.

## On a billet image

The gate above was run on a plain `ubuntu:24.04` root, never a billet image, and a billet image differs where it matters: it keeps GitHub's modes, `/opt` at 0777 and, after the completer installs `google-chrome`, `/opt/google` and everything in it at 0777, Chrome's program among it. On such an image every start answered `internal`, the engine's check of Chrome's path refusing it (ubuntu-01, 2026-12-01, #1022). A fork that starts a browser now has Chrome's path taken first (`billet guest browser harden`), and a session on that image started Chrome with the image's modes otherwise left as they were: [browser sessions](browser-sessions.md).

## Not established

- That no browser process exists in a golden, read from a real golden: one carrying the engine has been captured, and its forks started Chrome only once released and hardened ([browser sessions](browser-sessions.md)), but what ran in that golden at its capture was not listed.
