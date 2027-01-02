import { useQueryClient } from "@tanstack/react-query";
import { KeyRound, Plus, Search, Trash2 } from "lucide-react";
import { useState } from "react";
import { api } from "../api";
import type { KeyPair } from "../api";
import { copyText } from "../app/clipboard";
import { projectPath, useProject } from "../app/Layout";
import { keys, useKeyPairs, useKeyPairsOn } from "../app/queries";
import { fill, formatDateTime } from "../format";
import { useI18n } from "../i18n";
import { Alert, Breadcrumbs, Button, DescriptionList, Empty, Input, ListCard, Modal, Spinner, TableWrap, useSelection } from "../ui";
import { CreateKeyPairDialog } from "./keyPairParts";
import { BulkDeleteDialog, StaleAlert, useDeleteFailureText } from "./listParts";

// KeyPairs lists the key pairs of who is logged in. They are the same in every project.
export function KeyPairs() {
  const { t, language, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const queryClient = useQueryClient();
  const failureText = useDeleteFailureText();
  const on = useKeyPairsOn();
  const pairs = useKeyPairs();
  const [search, setSearch] = useState("");
  const [creating, setCreating] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [deleteError, setDeleteError] = useState("");
  const [shown, setShown] = useState<KeyPair>();

  const all = pairs.data ?? [];
  const query = search.trim().toLowerCase();
  const visible = all.filter((key) => !query || `${key.name} ${key.fingerprint}`.toLowerCase().includes(query));
  const selection = useSelection(visible, (key) => key.id);

  return (
    <>
      <Breadcrumbs crumbs={[{ label: projectName, to: projectPath(projectId) }, { label: t.navKeyPairs }]} />
      {deleteError && <Alert tone="error">{deleteError}</Alert>}
      <StaleAlert query={pairs} />
      <ListCard
        title={t.keyMine}
        count={pairs.data ? all.length : undefined}
        actions={
          <>
            <Button
              icon={Trash2}
              disabled={selection.picked.length === 0}
              onClick={() => {
                setDeleteError("");
                setDeleting(true);
              }}
            >
              {t.delete}
            </Button>
            <Button variant="primary" icon={Plus} onClick={() => setCreating(true)}>
              {t.keyCreate}
            </Button>
          </>
        }
        filters={
          <div className="toolbar-search row" style={{ flexWrap: "nowrap" }}>
            <Search size={16} className="muted" aria-hidden />
            <Input type="search" aria-label={t.keySearch} placeholder={t.keySearch} value={search} onChange={(event) => setSearch(event.target.value)} />
          </div>
        }
        selected={selection.picked.length > 0 ? fill(t.selectedCount, { n: selection.picked.length }) : undefined}
      >
        {on === undefined || pairs.isLoading ? (
          <Empty title={<Spinner label={t.loading} />} />
        ) : pairs.isError && !pairs.data ? (
          <div style={{ padding: 16 }}>
            <Alert tone="error">{errorText(pairs.error)}</Alert>
          </div>
        ) : all.length === 0 ? (
          <Empty icon={KeyRound} title={t.keyEmpty} />
        ) : visible.length === 0 ? (
          <Empty title={t.noMatch} />
        ) : (
          <TableWrap>
            <table className="table">
              <thead>
                <tr>
                  <th className="col-check">
                    <input type="checkbox" aria-label={t.vmSelectAll} checked={selection.allPicked} onChange={selection.toggleAll} />
                  </th>
                  <th>{t.name}</th>
                  <th>{t.keyType}</th>
                  <th>{t.keyFingerprint}</th>
                  <th>{t.created}</th>
                </tr>
              </thead>
              <tbody>
                {visible.map((key) => (
                  <tr key={key.id} className={selection.isPicked(key) ? "is-selected" : undefined}>
                    <td className="col-check">
                      <input
                        type="checkbox"
                        aria-label={fill(t.vmSelect, { name: key.name })}
                        checked={selection.isPicked(key)}
                        onChange={() => selection.toggle(key)}
                      />
                    </td>
                    <td>
                      <button type="button" className="text-btn" onClick={() => setShown(key)}>
                        {key.name}
                      </button>
                    </td>
                    <td className="cell-nowrap">{key.type}</td>
                    <td className="mono">{key.fingerprint}</td>
                    <td className="muted">{formatDateTime(key.createdAt, language)}</td>
                  </tr>
                ))}
              </tbody>
            </table>
          </TableWrap>
        )}
      </ListCard>

      {creating && <CreateKeyPairDialog onClose={() => setCreating(false)} />}
      {shown && <PublicKeyDialog pair={shown} onClose={() => setShown(undefined)} />}
      {deleting && (
        <BulkDeleteDialog
          noun={t.navKeyPairs}
          message={t.keyDeleteMessage}
          picks={selection.picked.map((key) => ({ id: key.id, name: key.name }))}
          remove={(pick) => api.deleteKeyPair(pick.id)}
          onClose={() => setDeleting(false)}
          onDone={(failures) => {
            setDeleting(false);
            setDeleteError(failureText(failures));
            selection.clear();
            void queryClient.invalidateQueries({ queryKey: keys.keyPairs });
          }}
        />
      )}
    </>
  );
}

function PublicKeyDialog({ pair, onClose }: { pair: KeyPair; onClose: () => void }) {
  const { t } = useI18n();
  const [copied, setCopied] = useState(false);
  return (
    <Modal
      title={pair.name}
      onClose={onClose}
      footer={
        <>
          <Button onClick={() => void copyText(pair.publicKey).then(setCopied)}>{copied ? t.copied : t.keyCopyPublic}</Button>
          <Button onClick={onClose}>{t.close}</Button>
        </>
      }
    >
      <DescriptionList
        items={[
          { label: t.keyType, value: pair.type },
          { label: t.keyFingerprint, value: <span className="mono">{pair.fingerprint}</span> },
          {
            label: t.keyPublic,
            value: (
              <span className="mono" style={{ wordBreak: "break-all" }}>
                {pair.publicKey}
              </span>
            ),
          },
        ]}
      />
    </Modal>
  );
}
