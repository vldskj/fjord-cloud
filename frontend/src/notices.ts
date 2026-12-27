import { useSyncExternalStore } from "react";

// What failed after its page was left. It lives outside any screen, like the uploads, and stays until the user closes
// it or is no longer the one logged in.
export type Notice = { id: number; title: string; reason: string; to: string };

let notices: Notice[] = [];
let nextId = 1;
let epoch = 0;
const listeners = new Set<() => void>();

function publish(next: Notice[]) {
  notices = next;
  listeners.forEach((listener) => listener());
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

export function useNotices(): Notice[] {
  return useSyncExternalStore(subscribe, () => notices);
}

export const noticeEpoch = () => epoch;

// addNotice drops what a page of an earlier login has to tell.
export function addNotice(of: number, notice: Omit<Notice, "id">) {
  if (of === epoch) {
    publish([...notices, { ...notice, id: nextId++ }]);
  }
}

export const closeNotice = (id: number) => publish(notices.filter((notice) => notice.id !== id));

export function forgetNotices() {
  epoch++;
  publish([]);
}
