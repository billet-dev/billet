# ADR-064: Chrome's directory checked at a browser golden's hold, as the guest's word

Accepted, 2026-12-16. Issue [#1109](https://github.com/billet-dev/billet/issues/1109). The design was approved by billet-manager on the reference deployment's owner's behalf, with one rule: the hold's match is the guest's word. It may refuse a golden, but "verified" is recorded and shown as what the guest said at its hold, never as billet's own proof.

## Context

A browser golden is the Firecracker golden an application's browser sessions fork from (#1022, ADR-047). Its Chrome is the licensed component a deployment's completion installs from Google's package into billet's published image ([#584](https://github.com/billet-dev/billet/issues/584)), and every session runs it.

GitHub's template leaves `/opt` writable by every account, and billet's completer gives Chrome's own directory the same modes. The engine takes Chrome's path on every fork before it starts a browser (`billet guest browser harden`), which makes the directory root's alone from then on. Until then, anything that ran in the image could have replaced what Chrome loads, and every session forked from a golden captured afterwards would run it.

Part A ([#2164](https://github.com/billet-dev/billet/pull/2164)) records what a completion's guest said of Chrome's directory once it installed Chrome. It records version 1 of `guestbrowser.Digest`, under the generation's `billet.chrome_v1`. The digest covers every file and link below the directory: the kind, the path and the contents or target of each. Modes, owners, times and directories (but by what they hold) are left out. This decision is part B: what is compared, where, and what is recorded of it.

## Decision

**The build's guest checks Chrome's directory once, at its hold, before it answers anything.**

- A browser golden's build on Firecracker is launched saying so (`WorkspaceCommand.BrowserGolden`, wire 126).
- Its node reads the digest the build's own generation recorded, for the exact generation its root is cloned from. It reads only once the clone has settled which generation that is: a browser golden names its image by an alias such as `chrome@verified`, which resolves at the clone and may take the next generation. The node records the generation and its digest in the build's jail, and gives the digest to the guest in its metadata (`golden-chrome`).
- At its hold, the guest takes Chrome's path (harden), digests the directory and compares the result with the digest it was given. The digest refuses a file that any process still holds open for writing, by a read lease, since harden changes modes and revokes no open descriptor; a process that opened one before the path was taken could otherwise write after the digest. It does this once, before it answers its first connection, because a cold digest of Chrome's 479 MB took 3.1–4.3 s on billet-testenv's local disk (2026-12-16). That is past what the hold may spend on one connection, and nothing of a lease runs in a build to change the directory afterwards.

**Anything but a match is unfit, where a digest was given.** The build is unfit (`guesthold.RefusedChrome`, `nodeapi.UnfitChrome`), and the golden fails once it is still unfit past the capture's grace (#2157). Each of these counts:

- a mismatch;
- a path that could not be taken;
- a digest that could not be made, which whoever could write the directory could cause with a fifo;
- a digest given that is not one;
- metadata that could not be read.

**A build given no digest compares nothing, and holds as unverified.** Its generation's completion said none: it was imported before part A, or by an image whose billet predates the digest, or its digest was refused, which a completion records apart under `billet.chrome_v1_refused` and `billet check` says (#2168). Such a build takes nothing, as every browser golden's build did before this.

**What the guest said is recorded on the golden as its word.**

- The capture asks the hold what it found (`guesthold.AskChrome`). It counts the answer as verified only where the guest says it matched, the digest it names is the one the node recorded giving it, and that digest was read for the generation the build booted. Where a digest was given and the answer was not heard, the capture attempt fails and is asked again, rather than a golden recorded unverified for good on a word it never heard. Only an answer lost in transit is asked again. A guest whose billet predates the question is told apart by its silence, and a guest that answers what is not an answer would answer so on every asking; the golden of either reads unverified, never asked for ever.
- The plane records `verified` only from a node at wire 126 or later that says so, and `unverified` for anything else, the silence of an older node or guest among it (migration 165, `goldens.chrome`, written once). It records the word before the golden's evidence, so a write that failed is asked again with the capture.
- A browser golden on another backend records nothing, since its build has no such hold. The same goes for one recorded before migration 165.
- `billet workspaces goldens show` says it as the guest's word, never as billet's proof. `billet check` says, for each generation that installed Chrome, whether its completion's guest said a digest.

## Consequences

- A golden whose Chrome changed between its image's completion and its capture is never published. Rebuilding it on a generation that is the completed image fixes it; nothing else does.
- "Verified" is the word of a guest whose image billet built and whose completion billet ran, in a microVM where Google's installer had just run as root. It says what that guest found, not what billet proved. A guest that lies is outside what this checks.
- The digest covers Chrome's directory and nothing else. What a link out of it leads to is outside it; harden admits only a link to a plain file root alone may change. So are Chrome's policies under `/etc/opt/chrome`, the system's libraries, and anything that runs before Chrome in a session.
- A generation imported before part A, or completed by an image whose billet predates the digest, builds browser goldens that read unverified until a completion by a newer billet records one.
- Not yet measured end to end: a real browser golden's build on Firecracker, which needs a guest image published with this billet. The digest itself was measured on real Chrome 159: unchanged by the completer's `chmod`, by harden, and by Chrome's own runs as root and as another account, and changed by one byte of a file.

## Prior art

None taken. The check is billet's own guest at billet's own hold, in the same three-answer shape as the barrier revision it already asks (#1321).
