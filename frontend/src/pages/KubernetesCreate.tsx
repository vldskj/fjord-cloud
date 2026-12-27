import { useMutation } from "@tanstack/react-query";
import type { FormEvent } from "react";
import { useState } from "react";
import { useNavigate } from "react-router";
import { api } from "../api";
import type { KubernetesClusterInput } from "../api";
import { projectPath, useProject } from "../app/Layout";
import { useAllSubnets, useKubernetesOn, useKubernetesVersions, useMachineTypes, useNetworks, useVPCNetworking } from "../app/queries";
import { useTellElsewhere } from "../app/leaving";
import { fill, formatBytes } from "../format";
import { useI18n } from "../i18n";
import { Alert, Button, Card, DescriptionList, Field, Input, PageHeader, Select } from "../ui";
import { SlowNote } from "./listParts";
import { fitsWorker, useRefreshClusters, workerCountOf, workerSizeText } from "./kubernetesParts";
import { NetworkingOffNotice } from "./networkingOff";

export function KubernetesCreate() {
  const { t, errorText } = useI18n();
  const { projectId, projectName } = useProject();
  const networking = useVPCNetworking();
  const on = useKubernetesOn();
  const versions = useKubernetesVersions();
  const navigate = useNavigate();
  const { orTell } = useTellElsewhere();
  const refresh = useRefreshClusters(projectId);
  const [name, setName] = useState("");
  const [count, setCount] = useState("1");
  // Undefined until there is a first one to start with. A pick that disappears is not replaced by another.
  const [pickedVersion, setVersion] = useState<string>();
  const [pickedNetwork, setNetwork] = useState<string>();
  const [pickedSubnet, setSubnet] = useState<string>();
  const [pickedType, setType] = useState<string>();

  if (pickedVersion === undefined && versions.length > 0) {
    setVersion(versions[0]);
  }
  const version = versions.find((item) => item === pickedVersion);
  const networkQuery = useNetworks(projectId);
  const networks = networkQuery.data ?? [];
  const network = networks.find((item) => item.id === pickedNetwork);
  if (pickedNetwork === undefined && networks.length > 0) {
    setNetwork(networks[0].id);
  }
  const allSubnets = useAllSubnets(projectId, networkQuery.data);
  const vpcSubnets = allSubnets.byNetwork.get(network?.id ?? "") ?? [];
  const subnets = vpcSubnets.filter((item) => item.type === "public");
  const subnet = subnets.find((item) => item.id === pickedSubnet);
  if (pickedSubnet === undefined && subnets.length > 0) {
    setSubnet(subnets[0].id);
  }
  const typeQuery = useMachineTypes();
  const types = typeQuery.data ?? [];
  const type = types.find((item) => item.id === pickedType && fitsWorker(item));
  const firstType = types.find(fitsWorker);
  if (pickedType === undefined && firstType) {
    setType(firstType.id);
  }

  const nameOk = /^[a-z]([a-z0-9-]{0,38}[a-z0-9])?$/.test(name.trim());
  const workerCount = workerCountOf(count);
  const valid = networking && on && nameOk && version && subnet && type && workerCount !== undefined;

  const create = useMutation({
    mutationFn: (body: KubernetesClusterInput) => orTell({ noun: t.nounCluster, verb: t.create, name: body.name }, api.createKubernetesCluster(projectId, body)),
    onSettled: refresh,
  });

  function submit(event: FormEvent) {
    event.preventDefault();
    if (!valid || create.isPending) {
      return;
    }
    create.mutate(
      { name: name.trim(), version, subnetId: subnet.id, machineTypeId: type.id, workerCount },
      // Passed here so that it does not run when the user has already left the page.
      { onSuccess: ({ id }) => navigate(projectPath(projectId, `kubernetes/${id}`), { replace: true }) },
    );
  }

  const loadError = networkQuery.error ?? allSubnets.error ?? typeQuery.error;
  const noSubnet = network && !allSubnets.loading && !allSubnets.error && subnets.length === 0;
  const total = (one: number | undefined, text: (n: number) => string) =>
    one === undefined || workerCount === undefined ? "—" : text(one * workerCount);

  return (
    <form onSubmit={submit} className="stack">
      <PageHeader
        crumbs={[
          { label: projectName, to: projectPath(projectId) },
          { label: t.kindClusters, to: projectPath(projectId, "kubernetes") },
          { label: t.k8sCreate },
        ]}
        title={t.k8sCreate}
      />
      {!networking ? <NetworkingOffNotice /> : on === false && <Alert tone="warning">{t.k8sOff}</Alert>}
      {loadError && <Alert tone="error">{errorText(loadError)}</Alert>}
      <fieldset className="fieldset-plain" disabled={create.isPending}>
        <div className="create-layout">
          <div className="stack">
            <Card title={t.vpcCreateBasics}>
              <div className="stack">
                <Field label={t.name} hint={t.k8sName} error={name.trim() !== "" && !nameOk && t.k8sName}>
                  {(id) => <Input id={id} value={name} maxLength={40} onChange={(event) => setName(event.target.value)} required autoFocus autoComplete="off" />}
                </Field>
                <Field label={t.k8sVersion}>
                  {(id) => (
                    <Select id={id} value={version ?? ""} onChange={(event) => setVersion(event.target.value)}>
                      {!version && <option value="">{t.createNotChosen}</option>}
                      {versions.map((item, index) => (
                        <option key={item} value={item}>
                          {index === 0 ? fill(t.k8sLatest, { version: item }) : item}
                        </option>
                      ))}
                    </Select>
                  )}
                </Field>
              </div>
            </Card>

            <Card title={t.navNetwork}>
              <div className="stack">
                <Field label={t.kindVPC}>
                  {(id) => (
                    <Select
                      id={id}
                      value={network?.id ?? ""}
                      onChange={(event) => {
                        setNetwork(event.target.value);
                        setSubnet(undefined);
                      }}
                    >
                      {!network && <option value="">{t.createNotChosen}</option>}
                      {networks.map((item) => (
                        <option key={item.id} value={item.id}>
                          {item.name} ({item.cidr})
                        </option>
                      ))}
                    </Select>
                  )}
                </Field>
                <Field label={t.detailSubnet} hint={t.k8sSubnetHint} error={noSubnet && t.k8sNoSubnet}>
                  {(id) => (
                    <Select id={id} value={subnet?.id ?? ""} onChange={(event) => setSubnet(event.target.value)}>
                      {!subnet && <option value="">{t.createNotChosen}</option>}
                      {subnets.map((item) => (
                        <option key={item.id} value={item.id}>
                          {item.name} ({item.cidr})
                        </option>
                      ))}
                    </Select>
                  )}
                </Field>
              </div>
            </Card>

            <Card title={t.k8sWorkers} actions={<span className="muted small">Ubuntu 24.04</span>}>
              <div className="stack">
                {typeQuery.isSuccess && !firstType && <Alert tone="warning">{t.k8sNoType}</Alert>}
                <div className="size-grid" role="radiogroup" aria-label={t.vmMachineType}>
                  {types.map((item) => (
                    <label className="choice" key={item.id}>
                      <input type="radio" name="machine-type" checked={item === type} disabled={!fitsWorker(item)} onChange={() => setType(item.id)} />
                      <span className="choice-title">{item.name}</span>
                      <span className="choice-sub">{workerSizeText(item)}</span>
                      <span className="choice-sub">{fitsWorker(item) ? fill(t.ctrDisk, { size: formatBytes(item.rootDiskBytes) }) : t.k8sSmallType}</span>
                    </label>
                  ))}
                </div>
                <Field label={t.k8sWorkerCount} error={workerCount === undefined && t.k8sWorkerCountError}>
                  {(id) => <Input id={id} type="number" min={0} step={1} value={count} onChange={(event) => setCount(event.target.value)} required />}
                </Field>
              </div>
            </Card>
          </div>

          <div className="create-summary">
            <Card title={t.createSummary}>
              <div className="stack">
                <DescriptionList
                  items={[
                    { label: t.k8sVersion, value: version ?? t.createNotChosen },
                    { label: t.detailSubnet, value: subnet ? `${network?.name} / ${subnet.name}` : t.createNotChosen },
                    { label: t.vmMachineType, value: type?.name ?? t.createNotChosen },
                    { label: t.k8sWorkerCount, value: workerCount === undefined ? "—" : fill(t.k8sWorkersValue, { n: workerCount }) },
                    { label: t.k8sTotalCpu, value: total(type?.cpu, String) },
                    { label: t.k8sTotalMemory, value: total(type?.memoryBytes, formatBytes) },
                    { label: t.k8sTotalDisk, value: total(type?.rootDiskBytes, formatBytes) },
                  ]}
                />
                <SlowNote pending={create.isPending} />
                {create.isError && <Alert tone="error">{errorText(create.error)}</Alert>}
                <Button type="submit" variant="primary" disabled={!valid} loading={create.isPending}>
                  {t.k8sCreate}
                </Button>
                <Button variant="ghost" onClick={() => navigate(projectPath(projectId, "kubernetes"))}>
                  {t.cancel}
                </Button>
              </div>
            </Card>
          </div>
        </div>
      </fieldset>
    </form>
  );
}
