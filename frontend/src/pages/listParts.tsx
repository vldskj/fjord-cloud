import { RefreshCw } from "lucide-react";
import { type ReactNode, useRef, useState } from "react";
import { fill } from "../format";
import { useSlow, useTellElsewhere } from "../app/leaving";
import { neverLoaded } from "../app/queries";
import { useI18n } from "../i18n";
import { Alert, Button, Modal } from "../ui";

// StaleAlert says that what is in sight is what loaded last, when only loading them again failed. Nothing is
// in sight any more when the API says that it is gone (createQueryClient).
export function StaleAlert({ query }: { query: { isError: boolean; data?: unknown; error: unknown } }) {
  const { t, errorText } = useI18n();
  return query.isError && query.data !== undefined ? (
    <Alert tone="error" title={t.loadStale}>
      {errorText(query.error)}
    </Alert>
  ) : null;
}

// NotLoaded says what did not load, where the rest of the screen works without it.
export function NotLoaded({
  query,
  children,
}: {
  query: { data?: unknown; errorUpdateCount: number; isFetching: boolean; refetch: () => unknown };
  children: ReactNode;
}) {
  const { t } = useI18n();
  return neverLoaded(query) ? (
    <Alert
      tone="error"
      action={
        <Button size="sm" loading={query.isFetching} onClick={() => void query.refetch()}>
          {t.tryAgain}
        </Button>
      }
    >
      {children}
    </Alert>
  ) : null;
}

// SlowNote says of a page's change that takes long that it goes on without the page.
export function SlowNote({ pending }: { pending: boolean }) {
  const { t } = useI18n();
  return useSlow(pending) ? <Alert tone="info">{t.slowChange}</Alert> : null;
}

// PartNotLoaded is for a file of the console that did not load, e.g. as a new version replaced it: the page has to load
// again, as the browser does not ask for the file a second time.
export function PartNotLoaded() {
  const { t } = useI18n();
  return (
    <Alert
      tone="error"
      action={
        <Button size="sm" icon={RefreshCw} onClick={() => window.location.reload()}>
          {t.screenReload}
        </Button>
      }
    >
      {t.screenLoadFailed}
    </Alert>
  );
}

// useFirstSeen tells when something was made, as it was when a dialog first showed it. The list behind the dialog goes on
// being refreshed, and may by then have another under the same ID.
export function useFirstSeen(things: ReadonlyArray<{ id: string; createdAt: string } | undefined>) {
  const seen = useRef(new Map<string, string>());
  for (const thing of things) {
    if (thing && !seen.current.has(thing.id)) {
      seen.current.set(thing.id, thing.createdAt);
    }
  }
  return (id?: string) => (id ? seen.current.get(id) : undefined);
}

export type DeletePick = {
  id: string;
  name: string;
  detail?: string;
  createdAt?: string; // for what gets its ID back when it is made again under the same name
  skip?: string; // why this pick is not deleted
};

export type DeleteFailure = { pick: DeletePick; error: unknown };

// BulkDeleteDialog lists the checked rows, says which are skipped and why, and deletes the rest together.
// The list is fixed when the dialog opens, so a refresh behind it does not change what the user confirms.
// onDone gets the deletes that failed; the dialog stays open while they run.
// It takes remove, which deletes one, or removeAll, which deletes all of them or none.
export function BulkDeleteDialog({
  noun,
  verb,
  count,
  message,
  picks: initialPicks,
  skipTitle,
  skipBody,
  notice,
  extra,
  onStart,
  remove,
  removeAll,
  onDone,
  onClose,
}: {
  noun: string; // what is deleted, as in "VPC 2개 삭제"
  verb?: string; // what the dialog does, when it is not a delete
  count?: string; // how many of them, as in "{n}명", when they are not things
  message: string;
  picks: DeletePick[];
  skipTitle?: string;
  skipBody?: string;
  notice?: string; // something the user should know before deleting, shown as a note
  extra?: ReactNode | ((running: boolean) => ReactNode); // more to see or choose, under the list; locked while running
  onStart?: () => void; // when delete is pressed, before the first remove: to fix what the removes are to take
  onDone: (failures: DeleteFailure[]) => void;
  onClose: () => void;
} & (
  | { remove: (pick: DeletePick) => Promise<unknown>; removeAll?: undefined }
  | { remove?: undefined; removeAll: (picks: DeletePick[]) => Promise<unknown> }
)) {
  const { t } = useI18n();
  const act = verb ?? t.delete;
  const counted = (n: number) => fill(count ?? t.countThings, { n });
  const [running, setRunning] = useState(false);
  const [done, setDone] = useState(0);
  const [picks] = useState(initialPicks);
  const { tell } = useTellElsewhere();
  const deletable = picks.filter((pick) => !pick.skip);

  async function removeEach(remove: (pick: DeletePick) => Promise<unknown>) {
    let left = deletable;
    let failures: DeleteFailure[] = [];
    // One pick may only go after another, such as a group that rules of another point to: try the ones that
    // failed again as long as some succeed.
    for (let before = left.length + 1; left.length > 0 && left.length < before; ) {
      before = left.length;
      const results = await Promise.allSettled(left.map((pick) => remove(pick).then(() => setDone((n) => n + 1))));
      failures = results.flatMap((result, index) => (result.status === "rejected" ? [{ pick: left[index], error: result.reason }] : []));
      left = failures.map((failure) => failure.pick);
    }
    return failures;
  }

  async function run() {
    onStart?.();
    setRunning(true);
    const failures = removeAll
      ? await removeAll(deletable).then(
          () => [],
          (error: unknown) => deletable.map((pick) => ({ pick, error })),
        )
      : await removeEach(remove);
    setRunning(false);
    const name = removeAll ? counted(failures.length) : failures.map(({ pick }) => pick.name).join(", ");
    tell({ noun, verb: act, name }, ...failures.map(({ error }) => error));
    onDone(failures);
  }

  return (
    <Modal
      title={picks.length > 1 ? fill(t.bulkDeleteTitleMany, { noun, verb: act, count: counted(picks.length) }) : fill(t.bulkDeleteTitle, { noun, verb: act })}
      onClose={() => {
        if (!running) {
          onClose();
        }
      }}
      footer={
        <>
          {running && remove && deletable.length > 1 && (
            <span className="muted small" role="status" style={{ alignSelf: "center" }}>
              {fill(t.bulkDeleteProgress, { done, all: deletable.length })}
            </span>
          )}
          <Button onClick={onClose} disabled={running}>
            {t.cancel}
          </Button>
          <Button variant="danger" disabled={deletable.length === 0} loading={running} onClick={run}>
            {deletable.length > 0 ? fill(t.bulkDeleteConfirm, { count: counted(deletable.length), verb: act }) : fill(t.bulkDeleteNothing, { verb: act.toLowerCase() })}
          </Button>
        </>
      }
    >
      <div className="stack">
        <p style={{ margin: 0 }}>{message}</p>
        <ul className="pick-list">
          {picks.map((pick) => (
            <li key={pick.id} className={pick.skip ? "is-skipped" : undefined}>
              <span className="cell-main">
                <strong>{pick.name}</strong>
                {pick.detail && <span className="cell-sub">{pick.detail}</span>}
              </span>
              <span className="pick-verdict">{pick.skip ? fill(t.bulkDeleteSkip, { reason: pick.skip }) : act}</span>
            </li>
          ))}
        </ul>
        {typeof extra === "function" ? extra(running) : extra}
        {notice && <Alert tone="info">{notice}</Alert>}
        {skipTitle && deletable.length < picks.length && (
          <Alert tone="warning" title={skipTitle}>
            {skipBody}
          </Alert>
        )}
        {removeAll && <SlowNote pending={running} />}
      </div>
    </Modal>
  );
}

// useDeleteFailureText says which deletes failed and why, in the given text or the one for things.
export function useDeleteFailureText(verb?: string, text?: string) {
  const { t, errorText } = useI18n();
  return (failures: DeleteFailure[]) => {
    const names = new Map<string, string[]>(); // by reason
    for (const { pick, error } of failures) {
      const reason = errorText(error);
      names.set(reason, [...(names.get(reason) ?? []), pick.name]);
    }
    return [...names]
      .map(([reason, failed]) =>
        fill(text ?? t.bulkDeleteFailed, { verb: (verb ?? t.delete).toLowerCase(), n: failed.length, names: failed.join(", "), reason }),
      )
      .join(" / ");
  };
}
