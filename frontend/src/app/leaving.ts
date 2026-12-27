// What a page does about a change that ends when the user may have gone elsewhere.
import { useCallback, useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router";
import type { NavigateOptions } from "react-router";

// useNavigateHere is useNavigate for as long as the page is in sight: a change that ends later must not take the user
// away from where they went meanwhile.
export function useNavigateHere() {
  const navigate = useNavigate();
  const here = useRef(true);
  useEffect(() => {
    here.current = true;
    return () => {
      here.current = false;
    };
  }, []);
  return useCallback(
    (to: string, options?: NavigateOptions) => {
      if (here.current) {
        void navigate(to, options);
      }
    },
    [navigate],
  );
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
