import { useMutation, useQueryClient } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { api } from "../api";
import type { KeyPair } from "../api";
import { keys } from "../app/queries";
import { makeSSHKey, PartMissing, publicKeyProblem } from "../app/sshKey";
import type { NewSSHKey } from "../app/sshKey";
import { fill } from "../format";
import { useI18n } from "../i18n";
import { Alert, Button, DescriptionList, Field, Input, Modal, Segmented, Textarea } from "../ui";
import { PartNotLoaded } from "./listParts";

const keyPairName = /^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$/;

// CreateKeyPairDialog makes a new key pair or registers a public key. The private half of a new one is only here, in
// the state of this dialog, and goes with it: it is in no request, no cache and no storage.
export function CreateKeyPairDialog({ onMade, onClose }: { onMade?: (key: KeyPair) => void; onClose: () => void }) {
  const { t, errorText } = useI18n();
  const queryClient = useQueryClient();
  const [mode, setMode] = useState<"new" | "register">("new");
  const [name, setName] = useState("");
  const [typed, setTyped] = useState("");
  // Kept when registering it fails, as the answer may have got lost: the same key again is then the one there is.
  const fresh = useRef<NewSSHKey>();
  const [privateFile, setPrivateFile] = useState("");
  const [step, setStep] = useState<"form" | "save" | "unsaved">("form");
  const [saved, setSaved] = useState(false);
  useEffect(
    () => () => {
      fresh.current = undefined;
    },
    [],
  );
  const create = useMutation({
    gcTime: 0, // a finished one would keep the key for minutes
    mutationFn: async () => {
      if (mode === "new") {
        fresh.current ??= await makeSSHKey();
        return api.createKeyPair(name.trim(), fresh.current.publicKey);
      }
      return api.createKeyPair(name.trim(), typed);
    },
    onSuccess: (key) => {
      onMade?.(key);
      if (mode === "new" && fresh.current) {
        setPrivateFile(fresh.current.privateFile(key.name));
        setStep("save");
      } else {
        onClose();
      }
    },
    onSettled: () => void queryClient.invalidateQueries({ queryKey: keys.keyPairs }),
  });

  const nameWrong = name.trim() !== "" && !keyPairName.test(name.trim());
  const problem = mode === "register" ? publicKeyProblem(typed) : undefined;
  const ready = keyPairName.test(name.trim()) && (mode === "new" || (typed.trim() !== "" && !problem));
  const file = `${create.data?.name}.pem`;

  function submit(event: FormEvent) {
    event.preventDefault();
    if (ready && !create.isPending) {
      create.mutate();
    }
  }

  function save() {
    const url = URL.createObjectURL(new Blob([privateFile], { type: "application/x-pem-file" }));
    const link = document.createElement("a");
    link.href = url;
    link.download = file;
    link.click();
    setTimeout(() => URL.revokeObjectURL(url), 1000); // some browsers read it after the click
    setSaved(true);
  }

  if (step === "unsaved") {
    return (
      <Modal
        key="unsaved"
        title={t.keyUnsaved}
        onClose={() => setStep("save")}
        footer={
          <>
            <Button onClick={() => setStep("save")}>{t.keyGoBack}</Button>
            <Button variant="danger" onClick={onClose}>
              {t.keyCloseUnsaved}
            </Button>
          </>
        }
      >
        {t.keyUnsavedBody}
      </Modal>
    );
  }
  if (step === "save" && create.data) {
    const close = () => (saved ? onClose() : setStep("unsaved"));
    return (
      <Modal
        key="save"
        title={t.keySave}
        onClose={close}
        footer={
          <>
            <Button onClick={close}>{t.close}</Button>
            <Button variant="primary" onClick={save}>
              {`${t.keySave} (${file})`}
            </Button>
          </>
        }
      >
        <div className="stack">
          <Alert tone="warning">{t.keySaveOnce}</Alert>
          <DescriptionList
            items={[
              { label: t.name, value: create.data.name },
              { label: t.keyFingerprint, value: <span className="mono">{create.data.fingerprint}</span> },
              {
                label: t.keyCommand,
                value: (
                  <span className="mono">
                    chmod 600 {file}
                    <br />
                    ssh -i {file} {t.keyCommandWhere}
                  </span>
                ),
              },
            ]}
          />
        </div>
      </Modal>
    );
  }
  return (
    <Modal
      key="form"
      title={t.keyCreate}
      onClose={() => !create.isPending && onClose()}
      footer={
        <>
          <Button variant="ghost" onClick={onClose} disabled={create.isPending}>
            {t.cancel}
          </Button>
          <Button type="submit" form="key-pair-form" variant="primary" disabled={!ready} loading={create.isPending}>
            {mode === "new" ? t.create : t.keyRegister}
          </Button>
        </>
      }
    >
      <form id="key-pair-form" onSubmit={submit}>
        <fieldset className="plain-fieldset stack" disabled={create.isPending}>
          <div>
            <Segmented
              label={t.keyHow}
              name="key-pair-mode"
              value={mode}
              onChange={(next) => {
                setMode(next);
                create.reset();
              }}
              options={[
                { value: "new", label: t.keyNew },
                { value: "register", label: t.keyRegisterPublic },
              ]}
            />
          </div>
          <Field label={t.name} hint={t.keyNameHint} error={nameWrong && t.errorINVALID_KEY_PAIR_NAME}>
            {(id) => <Input id={id} value={name} onChange={(event) => setName(event.target.value)} autoComplete="off" />}
          </Field>
          {mode === "register" && (
            <Field label={t.keyPublic} hint={t.keyPublicHint} error={problem && (problem.private ? t.errorPRIVATE_KEY_SENT : fill(t.errorINVALID_SSH_KEY, { line: problem.line }))}>
              {(id) => (
                <Textarea id={id} rows={3} value={typed} onChange={(event) => setTyped(event.target.value)} placeholder="ssh-ed25519 AAAA..." />
              )}
            </Field>
          )}
          {create.error instanceof PartMissing ? <PartNotLoaded /> : create.isError && <Alert tone="error">{errorText(create.error)}</Alert>}
        </fieldset>
      </form>
    </Modal>
  );
}
