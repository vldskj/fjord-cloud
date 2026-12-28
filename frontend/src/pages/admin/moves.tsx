// Moving running VMs to other hosts, on the page of the host that they are on.
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { useState } from "react";
import { Link } from "react-router";
import { api } from "../../api";
import type { Host, HostVirtualMachine, VMMove } from "../../api";
import { projectPath } from "../../app/Layout";
import { useTellElsewhere } from "../../app/leaving";
import { BUSY_REFRESH_MS, keys, LIST_REFRESH_MS, useHealth } from "../../app/queries";
import { fill, formatBytes, formatDateTime } from "../../format";
import { useI18n } from "../../i18n";
import type { Messages } from "../../i18n";
import { Alert, Badge, Button, Card, Modal, Spinner } from "../../ui";
import { NotLoaded, StaleAlert } from "../listParts";
import { whyNoVms } from "./hostParts";

export type Moves = ReturnType<typeof useMoves>;

// useMoves has the moves from and to a host. It is off, and has none, where the API does not move VMs.
export function useMoves(host: string) {
  const on = useHealth().data?.vmMoves ?? false;
  const ofHost = (move: VMMove) => move.fromHost === host || move.toHost === host;
  const goingOn = (moves?: VMMove[]) => (moves ?? []).filter((move) => !move.endedAt && ofHost(move));
  const query = useQuery({
    queryKey: keys.adminMoves,
    queryFn: ({ signal }) => api.admin.moves(signal),
    enabled: on,
    refetchInterval: ({ state }) => (goingOn(state.data).length > 0 ? BUSY_REFRESH_MS : LIST_REFRESH_MS),
  });
  const under = goingOn(query.data);
  return {
    on,
    query,
    busy: under.length > 0,
    under: (vmId: string) => under.find((move) => move.vmId === vmId),
    ended: (query.data ?? [])
      .filter((move) => move.endedAt && ofHost(move))
      .sort((a, b) => Date.parse(b.endedAt!) - Date.parse(a.endedAt!)),
  };
}

export function MovesNotLoaded({ moves }: { moves: Moves }) {
  const { t } = useI18n();
  return moves.on ? (
    <>
      <StaleAlert query={moves.query} />
      <NotLoaded query={moves.query}>{t.errorVM_MOVES_UNAVAILABLE}</NotLoaded>
    </>
  ) : null;
}

// MoveState is what a VM's row says of its move.
export function MoveState({ moves, vmId }: { moves: Moves; vmId: string }) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const move = moves.under(vmId);
  const cancel = useMutation({
    mutationFn: (move: VMMove) => api.admin.cancelMove(move.projectId, move.vmId),
    onSettled: () => queryClient.invalidateQueries({ queryKey: keys.adminMoves }),
  });
  if (!move) {
    return moves.query.data ? "—" : moves.query.isError ? t.statusUnknown : "";
  }
  const to = move.chosenHost && ` → ${move.chosenHost}`;
  return (
    <div className="cell-main">
      <span className="row">
        <Badge tone="info" dot>
          {move.stopping ? t.moveStopping : `${move.state === "Waiting" ? t.moveWaiting : t.moveMoving}${to}`}
        </Badge>
        {!move.stopping && (
          <Button size="sm" variant="ghost" aria-label={fill(t.moveCancelOf, { name: move.vmName })} loading={cancel.isPending} onClick={() => cancel.mutate(move)}>
            {t.cancel}
          </Button>
        )}
      </span>
      {cancel.isError && (
        <span className="field-error" role="alert">
          {errorText(cancel.error)}
        </span>
      )}
    </div>
  );
}

const reasons: Record<string, keyof Messages> = {
  NO_ROOM: "moveNoRoom",
  VM_STOPPED: "moveVmStopped",
  NOT_MOVABLE: "moveNotMovable",
  NOT_STARTED: "moveNotStarted",
  MOVE_FAILED: "moveBroken",
};

// RecentMoves are the moves from and to a host that ended, the last one first.
export function RecentMoves({ moves, host }: { moves: Moves; host: string }) {
  const { t, language } = useI18n();
  if (!moves.on || moves.ended.length === 0) {
    return null;
  }
  const results = { Done: ["success", t.moveDone], Failed: ["error", t.moveFailed], Canceled: ["warning", t.moveCanceled] } as const;
  return (
    <Card title={t.moveRecent} flush>
      <div className="table-wrap">
        <table className="table" aria-label={t.moveRecent}>
          <thead>
            <tr>
              <th>{t.nounVm}</th>
              <th>{t.audFromHost}</th>
              <th>{t.moveToHost}</th>
              <th>{t.moveResult}</th>
              <th>{t.moveEndedAt}</th>
            </tr>
          </thead>
          <tbody>
            {moves.ended.map((move) => {
              const [tone, text] = results[move.state as keyof typeof results];
              const reason = move.state === "Failed" && reasons[move.reason];
              return (
                <tr key={move.id}>
                  <td>
                    <Link to={projectPath(move.projectId, `vms/${move.vmId}`)}>{move.vmName}</Link>
                  </td>
                  <td>{move.fromHost}</td>
                  <td>{move.toHost || "—"}</td>
                  <td>
                    <div className="cell-main">
                      <span>
                        <Badge tone={tone} dot>
                          {text}
                        </Badge>
                      </span>
                      {reason && <span className="cell-sub">{String(t[reason])}</span>}
                      {move.state === "Failed" && move.detail && <span className="cell-sub mono">{move.detail}</span>}
                    </div>
                  </td>
                  <td>{formatDateTime(move.endedAt!, language)}</td>
                </tr>
              );
            })}
          </tbody>
        </table>
      </div>
    </Card>
  );
}

// MoveDialog moves the checked VMs, one request each. Those that could not be moved stay in it with the reason.
export function MoveDialog({ host, vms, onClose }: { host: string; vms: HostVirtualMachine[]; onClose: (moved: boolean) => void }) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const { tell } = useTellElsewhere();
  // Fixed when the dialog opens, so a refresh behind it does not change what is confirmed.
  const [picks] = useState(vms);
  const [left, setLeft] = useState(() => picks.filter((vm) => vm.movable));
  const [failed, setFailed] = useState<Record<string, unknown>>({});
  const [target, setTarget] = useState("");
  const [running, setRunning] = useState(false);
  const [moved, setMoved] = useState(false);
  const skipped = picks.filter((vm) => !vm.movable);
  const only = picks.length === 1 ? picks[0] : undefined;
  const hosts = useQuery({ queryKey: keys.adminHosts, queryFn: ({ signal }) => api.admin.hosts(signal) });
  const others = (hosts.data ?? []).filter((other) => other.name !== host);
  const why = (other: Host, memory: number) =>
    other.whyNoVms ? whyNoVms(other, t) : other.load && other.freeMemoryBytes < memory ? t.moveTooSmall : "";
  const smallest = Math.min(...left.map((vm) => vm.memoryBytes));
  const none = hosts.isSuccess && left.length > 0 && others.every((other) => why(other, smallest));

  async function run() {
    setRunning(true);
    const errors: Record<string, unknown> = {};
    for (const vm of left) {
      try {
        await api.admin.moveVM(vm, target);
        setMoved(true);
      } catch (error) {
        errors[vm.id] = error;
      }
    }
    setRunning(false);
    void queryClient.invalidateQueries({ queryKey: keys.adminMoves });
    void queryClient.invalidateQueries({ queryKey: keys.adminHosts });
    const failures = left.filter((vm) => errors[vm.id]);
    tell({ noun: t.nounVm, verb: t.move, name: failures.map((vm) => vm.name).join(", ") }, ...Object.values(errors));
    if (failures.length === 0) {
      onClose(true);
      return;
    }
    setLeft(failures);
    setFailed(errors);
  }

  const option = (value: string, title: string, sub?: string, disabled?: boolean) => (
    <label className="choice" key={value}>
      <input type="radio" name="move-target" checked={target === value} disabled={disabled || running} onChange={() => setTarget(value)} />
      <span className="choice-title">{title}</span>
      {sub && <span className="choice-sub">{sub}</span>}
    </label>
  );
  const close = () => {
    if (!running) {
      onClose(moved);
    }
  };
  return (
    <Modal
      title={only ? fill(t.moveTitleOne, { name: only.name }) : t.moveTitle}
      onClose={close}
      footer={
        <>
          <Button onClick={close} disabled={running}>
            {t.cancel}
          </Button>
          <Button variant="primary" loading={running} disabled={left.length === 0 || none} onClick={run}>
            {t.move}
          </Button>
        </>
      }
    >
      <div className="stack">
        {!only && left.length > 0 && (
          <div>
            <div className="choice-group-label">{fill(t.movePicked, { n: left.length })}</div>
            <ul className="pick-list">
              {left.map((vm) => (
                <li key={vm.id}>
                  <span className="cell-main">
                    <strong>{vm.name}</strong>
                    {failed[vm.id] !== undefined && (
                      <span className="field-error" role="alert">
                        {errorText(failed[vm.id])}
                      </span>
                    )}
                  </span>
                </li>
              ))}
            </ul>
          </div>
        )}
        {only && failed[only.id] !== undefined && <Alert tone="error">{errorText(failed[only.id])}</Alert>}
        {skipped.length > 0 && (
          <div>
            {!only && <div className="choice-group-label">{fill(t.moveSkipped, { n: skipped.length })}</div>}
            {only ? (
              <Alert tone="warning">{t.moveNotMovable}</Alert>
            ) : (
              <ul className="pick-list">
                {skipped.map((vm) => (
                  <li key={vm.id} className="is-skipped">
                    <span className="cell-main">
                      <strong>{vm.name}</strong>
                      <span className="cell-sub">{t.moveNotMovable}</span>
                    </span>
                  </li>
                ))}
              </ul>
            )}
          </div>
        )}
        {none && <Alert tone="warning">{t.errorHOST_UNAVAILABLE}</Alert>}
        {only && left.length > 0 && (
          <div role="radiogroup" aria-label={t.audToHost}>
            <div className="choice-group-label">{t.audToHost}</div>
            <div className="stack" style={{ gap: 8 }}>
              {option("", t.audAnyHost, undefined, none)}
              {others.map((other) => {
                const refused = why(other, only.memoryBytes);
                const free = other.load ? formatBytes(other.freeMemoryBytes) : t.statusUnknown;
                return option(other.name, other.name, refused || `${t.hostMemoryFree} ${free}`, Boolean(refused));
              })}
              {hosts.isLoading && <Spinner label={t.loading} />}
              {hosts.isError && !hosts.data && <Alert tone="error">{errorText(hosts.error)}</Alert>}
            </div>
          </div>
        )}
      </div>
    </Modal>
  );
}
