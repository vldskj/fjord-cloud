import { lazy, Suspense } from "react";
import { useI18n } from "../i18n";
import { Empty, Spinner } from "../ui";
import { PartNotLoaded } from "./listParts";

type ScreenConsoleProps = { projectId: string; vmId: string; running: boolean; standalone?: boolean };

// noVNC is loaded when a screen is first shown, not with the rest of the console.
const LazyScreenConsole = lazy(() =>
  import("./VMScreen").then(
    (m) => ({ default: m.ScreenConsole }),
    () => ({ default: PartNotLoaded as (props: ScreenConsoleProps) => JSX.Element }),
  ),
);

export function ScreenConsole(props: ScreenConsoleProps) {
  const { t } = useI18n();
  return (
    <Suspense fallback={<Empty title={<Spinner label={t.loading} />} />}>
      <LazyScreenConsole {...props} />
    </Suspense>
  );
}
