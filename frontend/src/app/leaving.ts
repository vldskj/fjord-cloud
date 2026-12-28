// What a page does about a change that ends when the user may have gone elsewhere.
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "react";
import { useNavigate } from "react-router";
import type { NavigateOptions } from "react-router";
import { fill } from "../format";
import { useI18n } from "../i18n";
import { addNotice, noticeEpoch } from "../notices";

// useHere tells whether the component is still in sight. A layout effect ends as the next page is put in its place; an
// ordinary one ends a moment later, and what failed in between would be told nowhere.
function useHere() {
  const here = useRef(true);
  useLayoutEffect(() => {
    here.current = true;
    return () => {
      here.current = false;
    };
  }, []);
  return here;
}

// useNavigateHere is useNavigate for as long as the page is in sight: a change that ends later must not take the user
// away from where they went meanwhile.
export function useNavigateHere() {
  const navigate = useNavigate();
  const here = useHere();
  return useCallback(
    (to: string, options?: NavigateOptions) => {
      if (here.current) {
        void navigate(to, options);
      }
    },
    [navigate, here],
  );
}

type Change = { noun: string; verb: string; name?: string };

// listPath is the list that a page belongs to: /projects/p/vms/web is one of /projects/p/vms.
const listPath = (path: string) => path.split("/").slice(0, path.startsWith("/admin/") ? 3 : 4).join("/");

// useTellElsewhere returns what tells of a change that failed, once the component that made it is out of sight. Until
// then that is up to the component. orTell does so for a request and passes the failure on.
export function useTellElsewhere() {
  const { t, errorText } = useI18n();
  const here = useHere();
  const [from] = useState(() => ({ epoch: noticeEpoch(), to: listPath(window.location.pathname) }));
  function tell({ noun, verb, name = "" }: Change, ...errors: unknown[]) {
    if (here.current || errors.length === 0) {
      return;
    }
    // An error without a text of its own shows the server's, which could repeat what was typed in.
    const reasons = errors.map(errorText).map((text) => (text.startsWith(`${t.requestFailed}: `) ? t.requestFailed : text));
    addNotice(from.epoch, {
      title: fill(t.failedElsewhere, { noun, verb, name }).replace(/[: ]+$/, ""),
      reason: [...new Set(reasons)].join(" / "),
      to: from.to,
    });
  }
  const orTell = <T,>(change: Change, work: Promise<T>) =>
    work.catch((error: unknown) => {
      tell(change, error);
      throw error;
    });
  return { tell, orTell };
}

const SLOW_MS = 15_000;

// useSlow turns true when something has been under way for long.
export function useSlow(pending: boolean) {
  const [slow, setSlow] = useState(false);
  useEffect(() => {
    if (!pending) {
      return;
    }
    const timer = window.setTimeout(() => setSlow(true), SLOW_MS);
    return () => {
      window.clearTimeout(timer);
      setSlow(false);
    };
  }, [pending]);
  return pending && slow;
}
