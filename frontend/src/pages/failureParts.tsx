// Why a backup's work or a restore failed, in words for whoever reads them.
import type { ReactNode } from "react";
import { useMe } from "../app/session";
import { useI18n } from "../i18n";
import type { Messages } from "../i18n";
import { Alert } from "../ui";

// whyText is a short phrase by the API's code; nothing for none, or for one this page does not know.
export function whyText(t: Messages, reason?: string): string | undefined {
  const key = `why${reason}`;
  return key in t ? t[key as keyof Messages] : undefined;
}

// useFailureWords is the phrase of a failure's code, and for admins the API's own sentence as well.
export function useFailureWords(reason?: string, message?: string): { why?: string; own?: string } {
  const { t } = useI18n();
  const me = useMe();
  return { why: whyText(t, reason), own: me.data?.role === "admin" ? message : undefined };
}

type FailureProps = { tone: "error" | "warning"; title: string; reason?: string; message?: string; action?: ReactNode };

// FailureAlert says what failed and why. The API's own sentence is for admins only.
export function FailureAlert({ tone, title, reason, message, action }: FailureProps) {
  const { t } = useI18n();
  const me = useMe();
  const why = whyText(t, reason);
  const own = me.data?.role === "admin" ? message : undefined;
  return (
    <Alert tone={tone} title={title} action={action}>
      {(why || own) && (
        <>
          {why}
          {own && (
            <div className="small mono" lang="en" style={{ overflowWrap: "anywhere" }}>
              {own}
            </div>
          )}
        </>
      )}
    </Alert>
  );
}
