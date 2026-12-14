// What a collaborator share means for its owner (ADR-051), which the owner acknowledges with each one:
// internal/workspace's ShareNotice, word for word. It is one JSON string, sharenotice.json, which the app
// imports and a test there decodes (TestTheAppSaysTheShareNoticeWordForWord), so neither can drop a
// sentence the other keeps.
import said from "./sharenotice.json";

export const shareNotice: string = said.notice;
