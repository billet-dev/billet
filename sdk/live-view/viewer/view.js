// The live view on a page (#1026, ADR-050): one session's screencast drawn on a canvas,
// and, for a viewer holding input, its pointer, touch, keys and text sent back. On a
// phone a tap focuses a native field mirroring the page's own (its type, inputmode and
// autocomplete), so the platform's keyboard, paste and password manager work; what is
// typed is sent with insertText and the field cleared. Two fingers zoom and pan here,
// never on the page. Nothing typed or shown is logged or stored.
//
// EVERY INPUT NAMES THE DOCUMENT IT WAS BEGUN ON: a press, a touch and the mirrored
// field each take the page and document shown when the person began, so the engine drops
// what was meant for a document the page has since left, and a change of document ends
// the mirrored field and whatever it held.

import {
  Arm,
  fillsField,
  CLICK_SLOP,
  COMMIT_WAIT,
  Clicks,
  DISPLAY_WAIT,
  Display,
  KIND,
  autocompleteFor,
  enterTypesNewLine,
  fieldTypeFor,
  keepsComposition,
  keepsField,
  Mirror,
  SENTINEL,
  SUBPROTOCOL,
  TOKEN_PROTOCOL,
  answerFrame,
  signInTooLong,
  buttonName,
  decodeFrame,
  decodeScreen,
  encodeFrame,
  endedWords,
  keyFromEvent,
  keyPress,
  kindOf,
  mirrorFor,
  tapInside,
  modifiers,
  pinchZoom,
  pointerFrame,
  readDialog,
  readJSON,
  textFrames,
  toPage,
  touchFrame,
} from "./core.js";

// How long after a tap the mirrored field waits for the page to say a field is focused
// before it lets the keyboard go: the engine reads the focus four times a second, and a
// view's budget may hold a frame back up to a second.
const FOCUS_WAIT = 2500;

// MAX_FOCUS bounds a focus report's bytes, as the engine bounds what it reads of a field.
const MAX_FOCUS = 4096;

// MAX_PAGES and MAX_PAGE_ENTRIES bound a page list's bytes and entries: room for the
// engine's own 64 pages at their longest (a 2048-byte title and address each, escaped at
// most six bytes a byte), and no more.
const MAX_PAGES = 2 * 1024 * 1024;
const MAX_PAGE_ENTRIES = 64;

// CHOICE_WAIT is how long, in milliseconds, a list of accounts is shown before one can be chosen.
const CHOICE_WAIT = 500;

// MAX_DIALOG bounds a dialog's report: an address, a message and a text of 2048 bytes each,
// escaped at most six bytes a byte.
const MAX_DIALOG = 64 * 1024;

// clock is the time a tap's authority and a click's count are measured on: monotonic, so
// a wall clock stepped back never stretches the moment a tap holds.
const clock = () => performance.now();

// began is when an event happened, on clock, which a busy page may handle much later.
const began = (ev) => Math.min(ev.timeStamp, clock());

// How long a view waits for its close after the engine said it ended.
const ENDED_WAIT = 3000;

// The keys the mirrored field sends as keys, with their modifiers, rather than type.
const MIRROR_KEYS = ["Tab", "Escape", "ArrowUp", "ArrowDown", "ArrowLeft", "ArrowRight", "Home", "End", "PageUp",
  "PageDown", "Delete"];

// sameDoc says a and b name the same page and document.
function sameDoc(a, b) {
  return !!a && !!b && a.page === b.page && a.doc === b.doc;
}

// focusDocOf is the page and document a focus report names, or null for one that names
// none (nothing focused, or an engine before it named them).
function focusDocOf(v) {
  if (!v || typeof v.page !== "string" || v.page === "" || !Number.isSafeInteger(v.doc) || v.doc <= 0) {
    return null;
  }
  return { page: v.page, doc: v.doc };
}



// LiveView draws the view into root's elements and speaks to the view's WebSocket.
// emit tells whoever embeds the page what happened, never what was shown or typed.
export class LiveView {
  constructor(root, emit) {
    this.root = root;
    this.emit = emit;
    this.stage = root.querySelector("#stage");
    this.surface = root.querySelector("#surface");
    this.canvas = root.querySelector("#screen");
    this.ctx = this.canvas.getContext("2d");
    this.status = root.querySelector("#status");
    this.pagesSelect = root.querySelector("#pages");
    this.keyboard = root.querySelector("#keyboard");
    this.mirrorWrap = root.querySelector("#mirror");
    this.endedBox = root.querySelector("#ended");
    this.recordingNote = root.querySelector("#recording");
    this.dialogFrom = root.querySelector("#dialog-from");
    this.dialogMessage = root.querySelector("#dialog-message");
    this.dialogText = root.querySelector("#dialog-text");
    this.dialogUser = root.querySelector("#dialog-user");
    this.dialogPassword = root.querySelector("#dialog-password");
    this.dialogButtons = root.querySelector("#dialog-buttons");
    this.dialogAccounts = root.querySelector("#dialog-accounts");
    // dialog is the one the page's script has open, or null: while there is one, nothing a
    // person does here is the page's.
    this.dialog = null;
    // answered is the dialog this person last answered, and astray whether one they were typing into
    // went without it: what they go on typing is meant for no page and no other dialog.
    this.answered = null;
    this.astray = false;
    // framed says a frame was read: the edge's session frame is taken only as the first.
    this.framed = false;
    this.meta = null;
    this.held = false;
    this.mirror = new Mirror();
    this.field = null;
    this.focus = null;
    this.focusDoc = null;
    // clicks counts a press's clicks, as a pointer event does not
    this.clicks = new Clicks();
    // arm is the mirrored field's authority, a person's own tap on one document: only
    // under it is a field shown, so a page that focuses a password field cannot raise a
    // field the platform fills by itself.
    this.arm = new Arm(FOCUS_WAIT);
    // THE TOUCHES ENDED ON THIS VIEW, as the engine counts them, where the last tap landed (null
    // for the keyboard button), and what the last focus report said of both (#1347).
    this.touches = 0;
    this.tapAt = null;
    this.focusWord = null;
    this.focusTimer = 0;
    this.drawing = false;
    this.pending = null;
    // display ends a view that connected and never showed the page (#1332).
    this.display = new Display(DISPLAY_WAIT);
    this.displayTimer = 0;
    this.opened = false;
    this.over = false;
    this.engineEnded = false;
    this.zoom = { scale: 1, x: 0, y: 0 };
    this.gesture = null;
    this.remoteTouch = null;
    this.press = null;
    this.starting = false;
    this.say("Connecting…");
  }

  // open connects with token, which is offered once in the WebSocket's subprotocols and
  // never kept: the caller's copy is its own to drop.
  open(url, token) {
    // THE DOCUMENT GOING (a reload, a navigation) ENDS THE VIEW, said to the embedder before
    // it goes, from the moment the view has a token, its socket made or not: what replaces
    // it may never boot or say anything.
    window.addEventListener("pagehide", () => {
      // A VIEW ALREADY ENDED, its page kept showing why, still says its page is going, once,
      // so its embedder takes the page away rather than leaving a reload with no token.
      if (this.over) {
        if (!this.departedSaid) {
          this.departedSaid = true;
          this.emit("ended", { why: "lost", code: 0, departed: true });
        }
        return;
      }
      this.departedSaid = true;
      this.finish("lost", "The view has closed.", 0, true);
    });
    let ws;
    try {
      ws = new WebSocket(url, [SUBPROTOCOL, TOKEN_PROTOCOL + token]);
    } catch {
      this.end(0);
      return;
    }
    ws.binaryType = "arraybuffer";
    this.ws = ws;
    ws.addEventListener("open", () => {
      this.opened = true;
      this.say("Waiting for the page…");
      this.emit("connected", {});
      this.display.visible(!document.hidden, clock());
      this.display.connected(clock());
      this.checkDisplay();
    });
    // A VIEW IN THE BACKGROUND may have its script frozen or throttled, its frames not
    // coming or not decoded: its first-display wait pauses until it shows.
    this.onVisibility = () => {
      this.display.visible(!document.hidden, clock());
      this.checkDisplay();
      this.choiceAt = clock() + CHOICE_WAIT;
    };
    document.addEventListener("visibilitychange", this.onVisibility);
    ws.addEventListener("message", (ev) => this.onMessage(ev.data));
    ws.addEventListener("close", (ev) => this.end(ev.code));
    this.listen();
  }

  // checkDisplay ends a view that has shown no picture of a page there was for DISPLAY_WAIT
  // since it connected, unless the engine has said the view ended, which its own close ends.
  // It is asked again by its timer, and whenever its wait may start again (a page listed,
  // the view shown); a paused wait keeps no timer.
  checkDisplay() {
    clearTimeout(this.displayTimer);
    if (this.over || this.engineEnded || !this.opened) {
      return;
    }
    const { step, after } = this.display.check(clock(), this.drawing);
    if (step === "end") {
      this.finish("no-picture", "No picture of the page could be shown.", 0);
    } else if (step === "wait") {
      this.displayTimer = setTimeout(() => this.checkDisplay(), Math.max(1, after) + 10);
    }
  }

  send(frame) {
    if (frame && this.ws && this.ws.readyState === WebSocket.OPEN && this.held && !this.over) {
      this.ws.send(frame);
      return true;
    }
    return false;
  }

  sendAll(frames) {
    for (const f of frames || []) {
      this.send(f);
    }
  }

  say(words) {
    this.status.textContent = words;
  }

  onMessage(data) {
    // A VIEW ENDED HERE reads nothing more its socket brings before it closes.
    if (this.over || !(data instanceof ArrayBuffer)) {
      return;
    }
    const frame = decodeFrame(data);
    if (!frame) {
      return;
    }
    const first = !this.framed;
    this.framed = true;
    // A SESSION STILL STARTING (#2453), as the edge says until its browser runs: whatever comes
    // after it says so no longer is the browser's.
    if (frame.kind === KIND.session && frame.payload.length <= MAX_FOCUS && (readJSON(frame.payload) || {}).starting === true) {
      this.starting = true;
      this.say("The browser is starting…");
      this.display.starting();
      this.checkDisplay();
    } else if (this.starting) {
      this.starting = false;
      this.say("Waiting for the page…");
      this.display.connected(clock());
      this.checkDisplay();
    }
    switch (frame.kind) {
      case KIND.session: {
        // THE EDGE'S OWN WORD, ITS FIRST FRAME ALONE (#1587): whether this session records the
        // hostnames its pages load. Any later one is not the edge's, and changes nothing.
        if (!first) {
          break;
        }
        const v = frame.payload.length <= MAX_FOCUS ? readJSON(frame.payload) : null;
        const records = !!(v && v.records_hosts === true);
        this.recordingNote.hidden = !records;
        this.emit("session", { records_hosts: records });
        break;
      }
      case KIND.frame: {
        const screen = decodeScreen(frame.payload);
        if (screen) {
          this.draw(screen);
        }
        break;
      }
      case KIND.focus:
        // A FOCUS IS A FEW SHORT WORDS: one larger is never parsed, and leaves nothing
        // focused (no field it confirmed outlives a report it cannot read).
        if (frame.payload.length <= MAX_FOCUS) {
          this.onFocus(readJSON(frame.payload));
        } else {
          this.focus = null;
          this.focusDoc = null;
          this.endMirror();
        }
        break;
      case KIND.pages:
        // A PAGE LIST IS THE ENGINE'S FEW PAGES: one larger is never parsed.
        if (frame.payload.length <= MAX_PAGES) {
          this.onPages(readJSON(frame.payload));
        } else {
          this.onPages(null);
        }
        break;
      case KIND.dialog:
        this.onDialog(frame.payload.length <= MAX_DIALOG ? readDialog(readJSON(frame.payload)) : null);
        break;
      case KIND.input: {
        const v = frame.payload.length <= MAX_FOCUS ? readJSON(frame.payload) : null;
        this.held = !!(v && v.held === true);
        this.root.classList.toggle("held", this.held);
        this.emit("input", { held: this.held });
        if (!this.held) {
          this.endMirror();
          this.dropGestures();
        }
        this.holdDialog();
        break;
      }
      case KIND.ended:
        // THE ENGINE ENDED THIS VIEW: its browser ended, or another viewer took input from
        // it. The close that follows says which, if it can.
        this.engineEnded = true;
        setTimeout(() => this.finish("ended", "This view has ended.", 0), ENDED_WAIT);
        break;
      case KIND.refused:
        this.finish("refused", "Too many people are watching this session.", 0);
        break;
    }
  }

  // draw shows the newest frame: one decode at a time, and a frame that arrives while
  // one is decoded replaces any waiting.
  draw(screen) {
    if (this.over) {
      return;
    }
    if (this.drawing) {
      this.pending = screen;
      return;
    }
    this.drawing = true;
    // A DECODER THAT THROWS AT ONCE (a WebView without createImageBitmap) fails this frame
    // as a decode does, so drawing ends.
    let decoded;
    try {
      decoded = createImageBitmap(new Blob([screen.jpeg], { type: "image/jpeg" }));
    } catch (err) {
      decoded = Promise.reject(err);
    }
    decoded
      .then((bitmap) => {
        // A DECODE THAT SETTLES AFTER THE VIEW ENDED shows nothing and says nothing.
        if (this.over) {
          bitmap.close();
          return;
        }
        if (this.canvas.width !== bitmap.width || this.canvas.height !== bitmap.height) {
          this.canvas.width = bitmap.width;
          this.canvas.height = bitmap.height;
          this.fit();
        }
        this.ctx.drawImage(bitmap, 0, 0);
        bitmap.close();
        this.display.drawn();
        if (this.meta && !sameDoc(this.meta, screen.meta)) {
          this.endMirror();
          this.dropGestures();
        }
        this.meta = screen.meta;
        this.showPicture();
        this.say(this.held ? "" : "Watching");
      })
      .catch(() => {
        if (!this.over) {
          this.say("A frame of the page could not be shown.");
        }
      })
      .finally(() => {
        this.drawing = false;
        const next = this.pending;
        this.pending = null;
        // A FRAME WAITING ON A VIEW THAT ENDED is drawn by no one: draw returns.
        if (next) {
          this.draw(next);
        }
      });
  }

  // showPicture shows the picture drawn last, but not under another page's dialog, which it would
  // seem to be asking.
  showPicture() {
    this.root.classList.toggle("showing", !!this.meta && (!this.dialog || this.dialog.page === this.meta.page));
  }

  // fit sizes the canvas to the stage, keeping the page's proportions.
  fit() {
    const box = this.stage.getBoundingClientRect();
    if (!this.canvas.width || !box.width || !box.height) {
      return;
    }
    const scale = Math.min(box.width / this.canvas.width, box.height / this.canvas.height);
    this.canvas.style.width = `${Math.floor(this.canvas.width * scale)}px`;
    this.canvas.style.height = `${Math.floor(this.canvas.height * scale)}px`;
    this.applyZoom();
  }

  onPages(v) {
    const select = this.pagesSelect;
    select.replaceChildren();
    const pages = v && Array.isArray(v.pages) ? v.pages.slice(0, MAX_PAGE_ENTRIES) : [];
    // A VIEW OF NO PAGE waits for the next as it always did: its first-display wait
    // pauses. A list counts the pages it names readably; one that could not be read, or
    // names something only in entries it could not, says nothing either way.
    const readable = pages.filter((p) => p && typeof p.id === "string").length;
    if (v && Array.isArray(v.pages) && (readable > 0 || pages.length === 0)) {
      this.display.pages(readable, clock());
      this.checkDisplay();
      if (this.over) {
        return;
      }
    }
    for (const p of pages) {
      if (!p || typeof p.id !== "string") {
        continue;
      }
      const opt = document.createElement("option");
      opt.value = p.id;
      // THE GUEST'S TEXT, as text: never markup on this origin.
      opt.textContent = String(p.title || p.url || "Untitled page").slice(0, 200);
      opt.selected = p.watched === true;
      select.append(opt);
    }
    this.root.classList.toggle("tabs", readable > 1);
  }

  // onDialog shows the dialog the page's script has open, or takes it away. Everything it says is
  // set as text, never markup on this origin.
  onDialog(dialog) {
    const same = !!dialog && !!this.dialog && dialog.page === this.dialog.page && dialog.id === this.dialog.id;
    if (same || (!dialog && !this.dialog)) {
      return;
    }
    if (dialog) {
      // WHAT THE PAGE SAW BEGIN IT IS TOLD THE END OF, by the engine once it takes input again.
      if (this.press) {
        this.releasePress(this.press.id);
      }
      if (this.remoteTouch) {
        this.send(touchFrame(this.remoteTouch.target, "cancel", []));
      }
    }
    const at = document.activeElement;
    const typing = [this.dialogText, this.dialogUser, this.dialogPassword].includes(at);
    if (typing && this.answered !== this.dialog) {
      this.astray = true;
      at.blur();
    }
    const answering = typing || [...this.dialogButtons.children, ...this.dialogAccounts.children].includes(at);
    this.dialog = dialog;
    this.root.classList.toggle("asking", !!dialog);
    this.showPicture();
    this.surface.inert = !!dialog;
    this.display.asking(!!dialog, clock());
    this.checkDisplay();
    if (!dialog) {
      // NOTHING TYPED OUTLIVES ITS DIALOG.
      this.dialogText.value = "";
      this.dialogUser.value = "";
      this.dialogPassword.value = "";
      this.dialogMessage.textContent = "";
      this.dialogButtons.replaceChildren();
      this.dialogAccounts.replaceChildren();
      // BACK TO THE PAGE, for a person who was on the dialog and not choosing another page.
      if (this.held && answering && !this.astray) {
        this.surface.focus({ preventScroll: true });
      }
      return;
    }
    // THE PAGE TAKES NOTHING NOW: a press, a touch or a field begun before it is dropped.
    this.endMirror();
    this.dropGestures();
    this.dialogFrom.textContent = dialog.from;
    // READ FROM ITS TOP, who asks and what is given away, though its last button has the focus.
    this.dialogFrom.parentNode?.scrollTo?.(0, 0);
    this.dialogMessage.textContent = dialog.message;
    this.dialogText.hidden = dialog.text === null;
    this.dialogText.value = dialog.text ?? "";
    // A USER NAME AND A PASSWORD ARE FOR THE SIGN-IN THEY WERE TYPED INTO, and no other's.
    for (const field of [this.dialogUser, this.dialogPassword]) {
      field.hidden = !dialog.signin;
      field.value = "";
    }
    // EACH DIALOG'S BUTTONS ARE ITS OWN: a press begun on one dialog's never answers the next.
    // AN ACCOUNT TAKES NO CLICK MEANT FOR THE PAGE: the list can open under one, a double click's
    // second, so none is taken until the list has been in front of its person for CHOICE_WAIT with no
    // click on it. A press, of a pointer or a key, counts from when it began on that account, however
    // long it is held, and one not taken leaves the focus where it was: on an account, the next key
    // would choose it.
    this.choiceAt = clock() + CHOICE_WAIT;
    const button = (words, accept, account = null) => {
      const b = document.createElement("button");
      // WHEN A PRESS NOT YET A CLICK BEGAN, a pointer's and a key's apart: neither is the other's.
      let pointed = null;
      let keyed = null;
      b.type = "button";
      b.textContent = words;
      if (account !== null) {
        b.addEventListener("pointerdown", (ev) => {
          pointed = began(ev);
        });
        b.addEventListener("mousedown", (ev) => {
          if ((pointed ?? began(ev)) < this.choiceAt) {
            ev.preventDefault();
          }
        });
        b.addEventListener("keydown", (ev) => {
          if (!ev.repeat && (ev.key === "Enter" || ev.key === " ")) {
            keyed = began(ev);
          }
        });
        b.addEventListener("blur", () => {
          keyed = null;
        });
      }
      b.addEventListener("click", (ev) => {
        // A CLICK OF NO POINTER counts 0: a key's, or assistive technology's, which began with it.
        const from = (ev.detail === 0 ? keyed : pointed) ?? began(ev);
        if (ev.detail === 0) {
          keyed = null;
        }
        if (account !== null && from < this.choiceAt) {
          this.choiceAt = clock() + CHOICE_WAIT;
          return;
        }
        this.answer(dialog, accept, account);
      });
      return b;
    };
    const providers = new Set(dialog.accounts.map((a) => a.provider)).size;
    this.dialogAccounts.replaceChildren();
    for (const a of dialog.accounts) {
      this.dialogAccounts.append(button([a.name, a.email, providers > 1 ? a.provider : ""].filter(Boolean).join("\n"), true, a.at));
    }
    this.dialogButtons.replaceChildren();
    if (dialog.cancel) {
      this.dialogButtons.append(button(dialog.cancel, false));
    }
    if (dialog.ok) {
      this.dialogButtons.append(button(dialog.ok, true));
    }
    this.holdDialog();
  }

  // holdDialog gives the open dialog to a person who may answer, and takes back what one who no
  // longer may had typed.
  holdDialog() {
    for (const field of [this.dialogText, this.dialogUser, this.dialogPassword]) {
      field.readOnly = !this.held;
    }
    for (const b of this.dialogAccounts.children) {
      // GIVEN THE INPUT UNDER A CLICK, a person has seen nothing to choose yet either.
      if (b.disabled && this.held) {
        this.choiceAt = clock() + CHOICE_WAIT;
      }
      b.disabled = !this.held;
    }
    if (!this.dialog) {
      return;
    }
    if (this.held && !this.astray && document.activeElement !== this.pagesSelect) {
      const last = this.dialogButtons.children[this.dialogButtons.children.length - 1];
      (this.dialog.signin ? this.dialogUser : this.dialog.text === null ? last : this.dialogText).focus({ preventScroll: true });
    } else if (!this.held) {
      this.dialogText.value = this.dialog.text ?? "";
      this.dialogUser.value = "";
      this.dialogPassword.value = "";
    }
  }

  // answer sends a person's answer to dialog, if it is the one shown; it goes away once the engine
  // says it closed.
  answer(dialog, accept, account = null) {
    if (dialog === this.dialog) {
      const frame = answerFrame(dialog, accept, this.dialogText.value, this.dialogUser.value, this.dialogPassword.value, account);
      if (frame) {
        this.answered = dialog;
        this.astray = false;
        this.send(frame);
      } else {
        // TOO LONG TO SEND: back to what is to be shortened, and never to a page behind it.
        const long = signInTooLong(this.dialogUser.value) ? this.dialogUser : this.dialogPassword;
        (dialog.signin ? long : this.dialogText).focus();
      }
    }
  }

  // onDialogKey is a key while a dialog is open. A KEY HELD SINCE BEFORE IT OPENED answers nothing:
  // the Enter that sent a form is still down when the page asks.
  onDialogKey(ev) {
    if (ev.target === this.pagesSelect) {
      return;
    }
    if (ev.repeat && (ev.key === "Enter" || ev.key === " " || ev.key === "Escape")) {
      ev.preventDefault();
    } else if (ev.key === "Escape") {
      ev.preventDefault();
      this.answer(this.dialog, false);
    } else if (ev.key === "Enter" && ev.target === this.dialogUser && !ev.isComposing) {
      ev.preventDefault();
      this.dialogPassword.focus();
    } else if (ev.key === "Enter" && [this.dialogText, this.dialogPassword].includes(ev.target) && !ev.isComposing) {
      ev.preventDefault();
      this.answer(this.dialog, true);
    }
  }

  // onFocus is the page's word on which field it has in focus. A field is mirrored only
  // under a person's tap, which arms it for one document: WAITING until the page names
  // the field the tap focused, then CONFIRMED for that field's kind (its element, type
  // and autocomplete). The page's focus leaving every field ends a confirmed field, and
  // so does its focus moving to a field of another kind once the tap's own time has
  // passed (a report a moment stale may name the field before); a waiting tap that no
  // field takes ends at FOCUS_WAIT. So a page can never raise a field, a password's or
  // an address's that the platform would fill, but under the person's own tap on it.
  onFocus(v) {
    this.root.classList.toggle("unheard", !!v && v.unheard === true);
    // A REPORT NAMING ITS DOCUMENT ONLY IN PART is no report, whatever it says is focused
    // (an engine names both or neither), and leaves nothing focused: no field it confirmed
    // outlives a report the viewer cannot place.
    const named = focusDocOf(v);
    if (!named && v && (v.page !== undefined || v.doc !== undefined)) {
      this.focus = null;
      this.focusDoc = null;
      this.endMirror();
      return;
    }
    this.focus = mirrorFor(v);
    // THE DOCUMENT THE FIELD IS IN, as the engine names it; an engine before it names
    // none, and its report is bound to the document shown when it came, so it never
    // counts for a later one.
    this.focusDoc = named || (this.focus && this.meta ? { page: this.meta.page, doc: this.meta.doc } : null);
    // AN ENGINE THAT COUNTS NO TOUCHES says neither where the field is nor when it was read.
    this.focusWord = v && Number.isSafeInteger(v.touches) && v.touches >= 0
      ? { touches: v.touches, dropped: Number.isSafeInteger(v.dropped) ? v.dropped : 0, boxes: v.boxes,
        fills: fillsField(this.focus) } : null;
    if (!this.held) {
      return;
    }
    const word = this.focusWord && { ...this.focusWord, inside: tapInside(this.tapAt, this.focusWord.boxes) };
    switch (this.arm.focus(kindOf(this.focus), this.focusDoc || this.meta, clock(), word)) {
      case "show":
        clearTimeout(this.focusTimer);
        this.showMirror(this.focus);
        break;
      case "end":
        this.endMirror();
        break;
    }
  }

  // showMirror makes the native field match the page's focused one. It is focused only
  // in a person's own gesture (a tap, the keyboard button), which is what a phone shows
  // its keyboard for.
  showMirror(want) {
    // THE FIELD THE PERSON'S TAP FOCUSED IS KEPT for a text area (keepsField, #1332), taking its
    // role in place. Unmeasured on a phone yet: whether Enter and a multi-line paste reach the
    // page from an input in a text area's role on every keyboard is #1330's run to say.
    const focused = !!this.field && document.activeElement === this.field;
    if (this.field && keepsField(this.field.dataset.element, this.field.dataset.role, focused, want)) {
      const keeps = keepsComposition(this.field.dataset.provisional === "1", focused,
        this.field.dataset.element, want.element);
      // CHANGED IN PLACE, so a field a person is typing into keeps the keyboard (a field
      // made anew outside the person's gesture would not raise it on a phone); a change
      // of kind starts it empty, so a composition begun for one field is never sent to
      // the next.
      const changed = this.field.dataset.kind !== kindOf(want);
      // A COMPOSITION UNDER WAY FOR THE LAST FIELD is dropped to its end and its commit; one
      // already being dropped stays as it is (clearField carries it), never begun again.
      // DROPPED BEFORE THE FIELD IS RESHAPED: a browser may end the composition as the
      // field's type changes, and its end must find it dropped.
      // THE TAP'S OWN FIELD TAKING ITS ROLE keeps what the person is composing in it
      // (keepsComposition): it is the field they began on, not another.
      if (changed && !keeps) {
        if (this.mirror.composing) {
          this.mirror.discard();
        }
        this.clearField();
      }
      this.shape(this.field, want);
      this.field.dataset.kind = kindOf(want);
      // THE PAGE HAS NAMED THE FIELD: it is no longer the tap's own.
      delete this.field.dataset.provisional;
    } else {
      this.makeField(want);
    }
    this.mirrorWrap.querySelector("label").textContent = want.label;
    this.root.classList.add("typing");
  }

  // shape gives field the page's field's role, type, inputmode and autocomplete. An input
  // taking a text area's role is a plain text field whose Enter types a new line.
  shape(field, want) {
    field.dataset.role = want.element;
    field.setAttribute("enterkeyhint", enterTypesNewLine(want.element) ? "enter" : "go");
    const type = fieldTypeFor(field.tagName, want);
    if (type !== "" && field.type !== type) {
      field.type = type;
    }
    if (field.tagName === "INPUT" && want.element === "textarea") {
      field.setAttribute("aria-multiline", "true");
    } else {
      field.removeAttribute("aria-multiline");
    }
    if (want.inputmode) {
      field.setAttribute("inputmode", want.inputmode);
    } else {
      field.removeAttribute("inputmode");
    }
    field.setAttribute("autocomplete", autocompleteFor(field.tagName, want));
  }

  makeField(want) {
    const old = this.field;
    const field = document.createElement(want.element);
    // A NEW FIELD STARTS A NEW MIRROR: a composition the old field never ended is not
    // carried into it.
    this.mirror = new Mirror();
    field.id = "mirror-field";
    field.dataset.element = want.element;
    field.dataset.kind = kindOf(want);
    this.shape(field, want);
    // NOTHING IS KEPT TO CORRECT: the field holds one character between keystrokes.
    field.setAttribute("autocapitalize", "none");
    field.setAttribute("autocorrect", "off");
    field.setAttribute("spellcheck", "false");
    field.value = SENTINEL;
    // A FIELD REPLACED SAYS NOTHING MORE: a late event of the old field (a composition
    // ending as it leaves the page) reaches neither the new field's state nor the page.
    const live = () => this.field === field;
    field.addEventListener("beforeinput", (ev) => live() && this.beforeInput(ev));
    field.addEventListener("compositionstart", () => live() && this.mirror.compositionStart());
    field.addEventListener("compositionend", () => {
      if (!live()) {
        return;
      }
      this.act(this.mirror.compositionEnd(field.value, clock()));
      // A COMPOSITION'S TRAILING COMMIT, if a browser writes one, comes before the person
      // types again: what waits for it ends at their next key, or a second after the
      // composition's end at most, on the field's state as it is then.
      setTimeout(() => this.mirror.settleAfter(clock()), COMMIT_WAIT + 10);
    });
    field.addEventListener("input", (ev) => live() &&
      this.act(this.mirror.input(field.value, ev.isComposing, typeof ev.inputType === "string" ? ev.inputType : "")));
    field.addEventListener("keydown", (ev) => live() && this.mirrorKey(ev));
    field.addEventListener("focus", () => this.caretEnd());
    // THE NEW FIELD IS THE FIELD BEFORE THE OLD ONE LEAVES, so what the old one fires as
    // it is removed is already not live.
    this.field = field;
    if (old && old.parentNode) {
      const focused = document.activeElement === old;
      old.replaceWith(field);
      if (focused) {
        field.focus({ preventScroll: true });
      }
    } else {
      this.mirrorWrap.append(field);
    }
    return field;
  }

  caretEnd() {
    const f = this.field;
    try {
      f.setSelectionRange(f.value.length, f.value.length);
    } catch {
      // A field of a type without a selection (email) keeps its caret.
    }
  }

  // clearField empties the mirrored field and any composition, whatever it held, its
  // caret after its one character.
  clearField() {
    // A COMPOSITION BEING DROPPED, or one whose commit is awaited, stays so through the
    // field's emptying, with what it committed and when it ended.
    const { discarding, commit, endedAt, discarded } = this.mirror;
    this.mirror = new Mirror();
    if (discarding) {
      Object.assign(this.mirror, { discarding, commit, endedAt, discarded });
    }
    if (this.field) {
      this.field.value = SENTINEL;
      this.caretEnd();
    }
  }

  // beforeInput sends an edit the browser describes before it happens, exactly as it is
  // described, and stops it, so the field never holds it: typed text by its data, a paste
  // by its clipboard's text (a zero-width space in a password among it), a Backspace as a
  // Backspace. An edit it cannot stop, or one inside a composition, is the input event's.
  beforeInput(ev) {
    // A DISCARDED COMPOSITION'S COMMIT is dropped here too, not sent as typed text.
    // ONLY INSERTED TEXT CAN REPEAT A COMPOSITION'S COMMIT: a paste or a deletion is the
    // person's, and ends the wait for one.
    const inserted = (ev.inputType === "insertText" || ev.inputType === "insertCompositionText" ||
      ev.inputType === "insertFromComposition") && typeof ev.data === "string" ? ev.data : null;
    if (this.mirror.discarding && !ev.isComposing && ev.cancelable && this.mirror.repeatsCommit(inserted)) {
      ev.preventDefault();
      return;
    }
    if (!ev.cancelable || ev.isComposing || this.mirror.composing) {
      return;
    }
    let step = null;
    if (ev.inputType === "insertText" && typeof ev.data === "string" && ev.data !== "") {
      step = { send: ev.data, backspace: false, reset: true };
    } else if (ev.inputType === "insertFromPaste" && (typeof ev.data === "string" || ev.dataTransfer)) {
      const text = typeof ev.data === "string" ? ev.data : ev.dataTransfer.getData("text/plain");
      step = { send: text === "" ? null : text, backspace: false, reset: true };
    } else if (ev.inputType === "deleteContentBackward") {
      step = { send: null, backspace: true, reset: true };
    }
    if (step) {
      ev.preventDefault();
      this.act(step);
    }
  }

  // act sends what the mirror said, to the document the person opened it on, and clears
  // the field: what was typed for a document no longer shown is dropped.
  act(step) {
    if (this.tapLapsed() || !this.arm.holds(this.meta)) {
      if (step.reset) {
        this.clearField();
      }
      return;
    }
    if (step.backspace) {
      this.sendAll(keyPress(this.meta, "Backspace"));
    }
    if (step.send) {
      this.sendAll(textFrames(this.meta, step.send));
    }
    if (step.reset && this.field) {
      this.field.value = SENTINEL;
      this.caretEnd();
    }
  }

  // tapLapsed ends a tap whose moment has passed with no field confirmed, its timer late
  // or not, before anything typed under it is sent.
  tapLapsed() {
    if (this.arm.expire(clock()) === "end") {
      this.endMirror();
      return true;
    }
    return false;
  }

  // mirrorKey sends the keys a field does not type: Enter, Tab, the arrows and the like,
  // with their modifiers.
  mirrorKey(ev) {
    // THE PERSON'S OWN KEY, outside a composition, ends a discarded composition's wait for
    // its commit: what they type now is theirs.
    if (!ev.isComposing) {
      this.mirror.settle();
    }
    if (ev.isComposing || this.tapLapsed() || !this.arm.holds(this.meta)) {
      return;
    }
    const mods = modifiers(ev);
    if ((ev.key === "Enter" && !enterTypesNewLine(this.field.dataset.role)) || MIRROR_KEYS.includes(ev.key)) {
      ev.preventDefault();
      this.sendAll(keyPress(this.meta, ev.key, mods));
    } else if (ev.key === "Enter") {
      ev.preventDefault();
      this.sendAll(textFrames(this.meta, "\n"));
    }
  }

  // hideMirror hides the mirrored field and lets the keyboard go, keeping nothing in it.
  hideMirror() {
    this.root.classList.remove("typing");
    if (this.field && document.activeElement === this.field) {
      this.field.blur();
    }
    this.clearField();
  }

  // endMirror ends the mirrored field's authority: the field itself goes, so nothing of
  // its kind (a password's, an address's) is focused again before a new tap makes a field
  // for what the page then has in focus. The page's last word on its focus is kept.
  endMirror() {
    this.arm.end();
    clearTimeout(this.focusTimer);
    this.hideMirror();
    // NOTHING TYPED OUTLIVES ITS FIELD, a composition's commit among it.
    this.mirror = new Mirror();
    if (this.field) {
      this.field.remove();
      this.field = null;
    }
  }

  // dropGestures drops a press or a touch under way, its release or end with it: its
  // document left, input lost, or the view ended. A change of the mirrored field alone
  // never drops one, which still ends on the document it began on.
  dropGestures() {
    this.press = this.press ? { ...this.press, dropped: true } : null;
    this.remoteTouch = null;
    this.clicks.reset();
  }

  // focusMirror is called in a person's gesture: the keyboard comes up now, for the
  // document shown, and goes again once the tap's wait passes with no field reported
  // (a tap on something that is not a field brings no report), or the page reports one
  // taken away after the tap was confirmed. at is where on the page the tap landed, and null
  // for the keyboard button.
  focusMirror(at = null) {
    if (!this.held || !this.meta || this.dialog) {
      return;
    }
    // THE PAGE'S FIELD COUNTS ONLY ON THE DOCUMENT SHOWN: a field another document named
    // (the last one's, or the next one's before its frame) makes a plain field until the
    // document shown names one.
    // AND, ONCE THE ENGINE SAYS WHERE IT IS (#1347), only the field already shown, tapped where
    // it was last: the picture may have scrolled since. Any other tap waits for the report after
    // it, as one on no field does.
    this.tapAt = at;
    const typing = this.field && !this.field.dataset.provisional && this.focus && this.field.dataset.kind === kindOf(this.focus);
    const landed = !at || !this.focusWord || (typing && tapInside(at, this.focusWord.boxes));
    const current = landed && this.focus && sameDoc(this.focusDoc, this.meta) ? this.focus : null;
    this.arm.tap(this.meta, clock(), kindOf(current), at ? this.touches : null);
    const want = current || mirrorFor({ tag: "input", type: "text" });
    // A FIELD SHAPED FOR ONE OF THE PAGE'S FIELDS (the last document's password's) is never
    // focused again for a tap that names none: a plain field is made in its place, in this
    // gesture, and nothing it held goes on.
    const stale = this.field && this.field.dataset.kind !== kindOf(want);
    const made = !this.field || stale;
    const field = made ? this.makeField(want) : this.field;
    // THE TAP'S OWN FIELD, made for no field the page has named yet. A second tap before
    // the page named one makes it the second tap's own: what was being composed for the
    // first is dropped, so it never reaches a text area the second names, and the field is
    // plain again (its inputmode among it); what is composed after it is the second's.
    if (!current) {
      if (!made) {
        if (this.mirror.composing) {
          this.mirror.discard();
          this.clearField();
        }
        this.shape(field, want);
        field.dataset.kind = kindOf(want);
      }
      field.dataset.provisional = "1";
    } else if (field.dataset.provisional) {
      // THE TAP'S OWN FIELD BECOMES THE PAGE'S, as a report naming it would make it.
      this.shape(field, want);
      delete field.dataset.provisional;
    }
    // SHOWN BEFORE IT IS FOCUSED: a hidden field takes no focus, and the page's word on
    // which field it focused comes only after the tap that must raise the keyboard. ITS
    // LABEL THE TAP'S, the page's field's or a plain one's.
    this.mirrorWrap.querySelector("label").textContent = want.label;
    this.root.classList.add("typing");
    field.focus({ preventScroll: true });
    clearTimeout(this.focusTimer);
    // NO FIELD TOOK THE FOCUS in the tap's time: the tap's authority ends with it. A timer
    // that runs early waits out what is left of the moment.
    const check = () => {
      if (this.arm.expire(clock()) === "end") {
        this.endMirror();
        return;
      }
      const s = this.arm.state;
      if (s && s.phase === "waiting") {
        this.focusTimer = setTimeout(check, Math.max(1, FOCUS_WAIT - (clock() - s.at)));
      }
    };
    this.focusTimer = setTimeout(check, FOCUS_WAIT);
  }

  listen() {
    const s = this.surface;
    s.addEventListener("pointerdown", (ev) => this.onPointer(ev, "down"));
    s.addEventListener("pointermove", (ev) => this.onPointer(ev, "move"));
    s.addEventListener("pointerup", (ev) => this.onPointer(ev, "up"));
    s.addEventListener("pointercancel", (ev) => this.releasePress(ev.pointerId));
    s.addEventListener("lostpointercapture", (ev) => this.releasePress(ev.pointerId));
    s.addEventListener("wheel", (ev) => this.onWheel(ev), { passive: false });
    s.addEventListener("contextmenu", (ev) => ev.preventDefault());
    s.addEventListener("touchstart", (ev) => this.onTouch(ev, "start"), { passive: false });
    s.addEventListener("touchmove", (ev) => this.onTouch(ev, "move"), { passive: false });
    s.addEventListener("touchend", (ev) => this.onTouch(ev, "end"), { passive: false });
    s.addEventListener("touchcancel", (ev) => this.onTouch(ev, "cancel"), { passive: false });
    this.root.addEventListener("keydown", (ev) => (this.dialog ? this.onDialogKey(ev) : this.astray || this.onKey(ev)));
    // ONE EDITED SINCE is not answered: its person is still typing.
    for (const field of [this.dialogText, this.dialogUser, this.dialogPassword]) {
      field.addEventListener("input", () => { this.answered = null; });
    }
    // A PERSON'S OWN ACT says where what they type next goes.
    this.root.addEventListener("pointerdown", () => { this.astray = false; }, true);
    s.addEventListener("focus", () => { this.astray = false; });
    this.root.addEventListener("paste", (ev) => {
      if (!this.dialog && !this.astray) {
        this.onPaste(ev);
      }
    });
    this.keyboard.addEventListener("click", () => this.focusMirror());
    this.pagesSelect.addEventListener("change", () => {
      this.send(encodeFrame(KIND.select, { id: this.pagesSelect.value }));
    });
    if (typeof ResizeObserver === "function") {
      new ResizeObserver(() => this.fit()).observe(this.stage);
    } else {
      window.addEventListener("resize", () => this.fit());
    }
    // HIDDEN AND SHOWN AGAIN BY ITS EMBEDDER, which the document's own visibility does not say
    // (measured in Chrome 2026-12-23, for one taken out of the page or moved off it, not for
    // visibility: hidden, which nothing here tells of): what is asked has been in front of nobody.
    if (typeof IntersectionObserver === "function") {
      new IntersectionObserver(() => {
        this.choiceAt = clock() + CHOICE_WAIT;
      }).observe(this.stage);
    }
  }

  // onPointer carries a mouse or a pen; a finger is onTouch's. A press, its moves and its
  // release go to the document it began on; a release outside the picture is sent at the
  // picture's edge, never back where the press was, so a press the person dragged away
  // does not complete as a click. A release or a drag with no press of its own (its
  // press dropped with its document) sends nothing.
  onPointer(ev, type) {
    if (ev.pointerType === "touch" || !this.meta || !this.held) {
      return;
    }
    const rect = this.canvas.getBoundingClientRect();
    const press = this.press;
    if (type === "down") {
      // ONE PRESS AT A TIME, as the remote page has one mouse: a second pointer's press
      // while one is held sends nothing, so the first's release still finds its press.
      if (press && !press.dropped) {
        return;
      }
      const at = toPage(this.meta, rect, ev.clientX, ev.clientY);
      if (!at) {
        return;
      }
      this.surface.focus({ preventScroll: true });
      this.surface.setPointerCapture(ev.pointerId);
      // THE CLICK COUNT IS THE VIEWER'S OWN: a pointer event's detail is 0, so a double
      // or triple click is counted here, from presses near in time and place.
      const button = buttonName(ev.button);
      const clicks = this.clicks.press(button, ev.clientX, ev.clientY, clock(), this.meta);
      this.press = { id: ev.pointerId, target: { page: this.meta.page, doc: this.meta.doc }, at,
        button, clicks, dropped: false, x: ev.clientX, y: ev.clientY };
      ev.preventDefault();
      this.send(pointerFrame(this.press.target, "down", at, ev, { button, clicks }));
      return;
    }
    if (press && press.id === ev.pointerId) {
      ev.preventDefault();
      if (type === "up") {
        this.press = null;
      }
      // A PRESS THAT TRAVELLED IS A DRAG: the next press counts from one.
      if (Math.abs(ev.clientX - press.x) > CLICK_SLOP || Math.abs(ev.clientY - press.y) > CLICK_SLOP) {
        this.clicks.reset();
      }
      if (press.dropped) {
        return;
      }
      // A RELEASE OUTSIDE THE PICTURE AS THE PERSON SEES IT (beyond the stage that clips a
      // zoomed canvas) cannot be placed: it counts no click, at the page's corner.
      const box = this.stage.getBoundingClientRect();
      const visible = ev.clientX >= Math.max(rect.left, box.left) && ev.clientX <= Math.min(rect.right, box.right) &&
        ev.clientY >= Math.max(rect.top, box.top) && ev.clientY <= Math.min(rect.bottom, box.bottom);
      const mapped = visible || type === "move" ? toPage(this.meta, rect, ev.clientX, ev.clientY, true) : null;
      const button = type === "move" ? "none" : press.button;
      // A RELEASE WHOSE PLACE CANNOT BE MAPPED counts no click, at the page's corner, and
      // the next press counts from one; one that can carries its press's count.
      const clicks = type === "move" || !mapped ? 0 : press.clicks;
      if (type === "up" && !mapped) {
        this.clicks.reset();
      }
      this.send(pointerFrame(press.target, type, mapped || { x: 0, y: 0 }, ev, { button, clicks }));
      return;
    }
    // A HOVER: no button held, on the picture, to the document shown, and no other
    // pointer's press live, whose drag the remote mouse is making.
    const at = toPage(this.meta, rect, ev.clientX, ev.clientY);
    if (type !== "move" || (ev.buttons | 0) !== 0 || !at || (press && !press.dropped)) {
      return;
    }
    this.send(pointerFrame(this.meta, "move", at, ev, { button: "none", clicks: 0 }));
  }

  // releasePress lets go the press of pointer id that the pointer's capture or the
  // platform ended: at the page's corner, away from what was pressed, with no click
  // counted, so it completes as little as a release can.
  releasePress(id) {
    const press = this.press;
    if (!press || press.id !== id) {
      return;
    }
    this.press = null;
    // A CANCELLED PRESS IS NO CLICK: the next press counts from one.
    this.clicks.reset();
    if (press.dropped) {
      return;
    }
    this.send(pointerFrame(press.target, "up", { x: 0, y: 0 }, { buttons: 0 }, { button: press.button, clicks: 0 }));
  }

  onWheel(ev) {
    if (!this.meta || !this.held) {
      return;
    }
    const at = toPage(this.meta, this.canvas.getBoundingClientRect(), ev.clientX, ev.clientY);
    if (!at) {
      return;
    }
    ev.preventDefault();
    const unit = ev.deltaMode === 1 ? 16 : ev.deltaMode === 2 ? 400 : 1;
    const clamp = (v) => Math.max(-10000, Math.min(10000, v * unit));
    this.send(pointerFrame(this.meta, "wheel", at, ev, { dx: clamp(ev.deltaX), dy: clamp(ev.deltaY) }));
  }

  // onTouch sends one finger to the page as touches, to the document the touch began on;
  // a second finger takes the gesture here, as a zoom and a pan of the picture, and
  // cancels the page's touch.
  onTouch(ev, type) {
    ev.preventDefault();
    const touches = [...ev.touches];
    if (touches.length >= 2 || this.gesture) {
      if (this.remoteTouch) {
        this.send(touchFrame(this.remoteTouch.target, "cancel", []));
        this.remoteTouch = null;
      }
      this.localGesture(touches);
      return;
    }
    if (!this.meta || !this.held) {
      return;
    }
    const rect = this.canvas.getBoundingClientRect();
    // SEEN is the picture as the person sees it: the canvas, zoomed or not, within the
    // stage that clips it. A contact outside it is off the picture, wherever the canvas
    // would place it.
    const box = this.stage.getBoundingClientRect();
    const seen = (t) => t.clientX >= Math.max(rect.left, box.left) && t.clientX <= Math.min(rect.right, box.right) &&
      t.clientY >= Math.max(rect.top, box.top) && t.clientY <= Math.min(rect.bottom, box.bottom);
    if (type === "start" || type === "move") {
      // A CONTACT THAT TRAVELLED is a drag, wherever it ends and whether or not it left the
      // picture on the way: it never arms the field.
      if (this.remoteTouch && touches[0] &&
          Math.hypot(touches[0].clientX - this.remoteTouch.x, touches[0].clientY - this.remoteTouch.y) >= 12) {
        this.remoteTouch.moved = true;
      }
      const points = [];
      for (const t of touches) {
        const at = seen(t) ? toPage(this.meta, rect, t.clientX, t.clientY) : null;
        if (at) {
          points.push({ x: at.x, y: at.y, id: t.identifier & 0xfffff });
        }
      }
      if (points.length === 0) {
        // A CONTACT THAT LEFT THE PICTURE is cancelled on the page, never ended there: a
        // touch whose moves went unseen would read as a tap where it began.
        if (type === "move" && this.remoteTouch) {
          this.send(touchFrame(this.remoteTouch.target, "cancel", []));
          this.remoteTouch = null;
        }
        return;
      }
      if (type === "start") {
        this.remoteTouch = { at: clock(), x: touches[0].clientX, y: touches[0].clientY,
          target: { page: this.meta.page, doc: this.meta.doc }, moved: false, on: { x: points[0].x, y: points[0].y } };
      }
      if (this.remoteTouch) {
        this.send(touchFrame(this.remoteTouch.target, type, points));
      }
      return;
    }
    if (this.remoteTouch) {
      const tap = this.remoteTouch;
      this.remoteTouch = null;
      const t = ev.changedTouches[0];
      // A CONTACT LIFTED OFF THE PICTURE is cancelled on the page, never ended where it last
      // was, and raises nothing.
      const off = type === "end" && (!t || !seen(t) || !toPage(this.meta, rect, t.clientX, t.clientY));
      if (this.send(touchFrame(tap.target, off ? "cancel" : type, [])) && type === "end" && !off) {
        this.touches++;
      }
      // A TAP IS A PERSON'S GESTURE: the keyboard comes up in it, or never.
      if (type === "end" && t && !off && !tap.moved && sameDoc(tap.target, this.meta) && clock() - tap.at < 600 &&
          Math.hypot(t.clientX - tap.x, t.clientY - tap.y) < 12) {
        this.focusMirror(tap.on);
      } else {
        // A TOUCH THAT IS NO TAP (a swipe) moves what is under the last one: where that landed
        // says nothing of a report that counts this one too.
        this.tapAt = null;
      }
    }
  }

  // localGesture zooms and pans the picture, keeping the point under the fingers' middle
  // where it was when the pinch began.
  localGesture(touches) {
    if (touches.length < 2) {
      this.gesture = touches.length === 0 ? null : this.gesture;
      return;
    }
    const [a, b] = touches;
    const mid = { x: (a.clientX + b.clientX) / 2, y: (a.clientY + b.clientY) / 2 };
    const dist = Math.hypot(a.clientX - b.clientX, a.clientY - b.clientY) || 1;
    if (!this.gesture) {
      const r = this.surface.getBoundingClientRect();
      // THE SURFACE'S CENTRE UNMOVED: the transform scales about it, so its moved centre
      // less the translation is where it sits.
      const centre = { x: r.left + r.width / 2 - this.zoom.x, y: r.top + r.height / 2 - this.zoom.y };
      this.gesture = { dist, mid, centre, start: { ...this.zoom } };
      return;
    }
    const g = this.gesture;
    this.zoom = pinchZoom(g.start, g.centre, g.mid, g.dist, mid, dist);
    this.applyZoom();
  }

  // applyZoom moves the picture, held so it never leaves the stage; at a scale of one it
  // sits where it was fitted.
  applyZoom() {
    const z = this.zoom;
    if (z.scale <= 1) {
      z.scale = 1;
      z.x = 0;
      z.y = 0;
    }
    const w = this.canvas.clientWidth;
    const h = this.canvas.clientHeight;
    const maxX = (w * (z.scale - 1)) / 2;
    const maxY = (h * (z.scale - 1)) / 2;
    z.x = Math.max(-maxX, Math.min(maxX, z.x));
    z.y = Math.max(-maxY, Math.min(maxY, z.y));
    this.surface.style.transform = `translate(${z.x}px, ${z.y}px) scale(${z.scale})`;
  }

  // onKey is a desktop keyboard on the picture alone: the mirrored field, the page list
  // and the buttons keep their own keys.
  onKey(ev) {
    if (!this.meta || !this.held || (ev.target !== this.surface && ev.target !== document.body)) {
      return;
    }
    // A KEY HELD ACROSS A CHANGE OF DOCUMENT repeats nothing into the next one: its press
    // was for the document before, and only a fresh press is for the one shown.
    if (ev.type === "keydown") {
      if (!ev.repeat) {
        this.keyDoc = { page: this.meta.page, doc: this.meta.doc };
      } else if (!sameDoc(this.keyDoc, this.meta)) {
        ev.preventDefault();
        return;
      }
    }
    const frames = keyFromEvent(this.meta, ev);
    if (frames) {
      ev.preventDefault();
      this.sendAll(frames);
    }
  }

  // onPaste types what was pasted on the picture, as text; the mirrored field's paste is
  // its input's.
  onPaste(ev) {
    if (!this.meta || !this.held || (ev.target !== this.surface && ev.target !== document.body)) {
      return;
    }
    const text = ev.clipboardData ? ev.clipboardData.getData("text/plain") : "";
    ev.preventDefault();
    if (text) {
      this.sendAll(textFrames(this.meta, text));
    }
  }

  // end is the view's close: its code says why, and a close with no code of its own after
  // the engine said it ended is that end.
  end(code) {
    if (this.engineEnded && ![4401, 4409, 4502, 1001].includes(code)) {
      this.finish("ended", "This view has ended.", code);
      return;
    }
    const { why, words } = endedWords(code, this.opened);
    this.finish(why, words, code);
  }

  // finish shows why the view ended, once, and tells the embedder.
  // departed says the page itself is going (its pagehide), which an embedder takes away
  // with it; a view that ended any other way is left showing why.
  finish(why, words, code, departed = false) {
    if (this.over) {
      return;
    }
    this.over = true;
    this.held = false;
    // A FRAME WAITING, perhaps the size of the engine's largest, is let go with the view.
    this.pending = null;
    clearTimeout(this.displayTimer);
    if (this.onVisibility) {
      document.removeEventListener("visibilitychange", this.onVisibility);
    }
    this.endMirror();
    this.dropGestures();
    this.onDialog(null);
    this.root.classList.remove("held", "typing", "unheard");
    this.root.classList.add("over");
    this.endedBox.querySelector("p").textContent = words;
    this.say("");
    this.emit("ended", departed ? { why, code, departed: true } : { why, code });
    if (this.ws && this.ws.readyState <= WebSocket.OPEN) {
      try {
        this.ws.close(1000);
      } catch {
        // Closed already.
      }
    }
  }
}
