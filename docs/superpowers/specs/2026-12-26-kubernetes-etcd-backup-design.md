# 관리형 쿠버네티스 etcd 백업 설계

사용자 클러스터의 데이터는 모두 Kamaji의 etcd 하나에 있다. 지금은 1개이고 백업이 없다(`deploy/dev/kamaji/README.md`). 사용자에게 기능을 열기 전에 이것을 막는다.

## 1. 목표

- etcd 볼륨이 깨지거나 지워져도 최대 6시간 전 상태로 모든 클러스터를 되돌린다.
- 되돌리는 절차가 문서에 있고, 실제로 해 본 것이다.

하지 않는 것:

- 클러스터 하나만 되돌리기. 스냅샷은 etcd 전체다. 클러스터마다 etcd를 두게 되면 다시 본다.
- 저장소 서버를 잃었을 때의 복구. 백업이 etcd와 같은 NFS에 있다. 제품 DB 백업(`deploy/kvirt/backup.yaml`)과 같은 한계다. 다른 장비로 복사하려면 둘 곳과 접속 키가 필요해서 사용자가 정해야 한다.
- 관리 클러스터 전체를 잃었을 때의 복구. etcd 밖의 인증서와 비밀번호(6절)까지 있어야 한다.
- 사용자 화면. 사용자가 할 일이 없다.

## 2. 방법 비교

| 방법 | 장점 | 단점 |
|---|---|---|
| **A. CronJob이 `etcdctl snapshot save`** (선택) | 새 구성 요소가 없다. DB 백업과 같은 모양이다 | 되돌리기는 사람이 한다. 스냅샷 사이의 변경은 잃는다 |
| B. etcd-backup-restore | 변경분도 저장한다 | etcd 옆에서 도는 구성 요소가 하나 늘고, Kamaji의 etcd 차트에는 넣을 자리를 찾지 못했다. 클러스터 5개에는 크다 |
| C. 볼륨 스냅샷 | 저장소가 한다 | 지금 etcd 볼륨의 저장소(`kvirt`, NFS)에서 되는지 확인하지 않았다 |
| D. Velero | Kamaji 문서가 안내하는 방법이다 | 그 문서도 데이터 저장소는 따로 되살리라고 한다 |

근거:

- etcd 3.6은 저장을 `etcdctl`, 복구를 `etcdutl`로 한다. 쿠버네티스에서 쓸 때는 `--bump-revision`과 `--mark-compacted`를 권한다: [etcd 재해 복구 문서](https://github.com/etcd-io/website/blob/main/content/en/docs/v3.6/op-guide/recovery.md).
- HyperShift도 같은 옵션(`--bump-revision 1000000000 --mark-compacted`)을 쓰고, 다른 폴더에 복구한 뒤 바꿔 넣는다: `openshift/hypershift@83195fd:control-plane-operator/controllers/hostedcontrolplane/v2/etcd/etcd-init.sh`.
- Kamaji 문서는 데이터 저장소를 잃었으면 컨트롤 플레인보다 먼저 되살리라고 한다: `clastix/kamaji@e38fcfc:docs/content/guides/backup-and-restore.md`.
- Kamaji의 etcd 차트에는 백업이 없다: `clastix/kamaji-etcd@b438bb2`의 `charts/kamaji-etcd/templates` 파일 목록과 `values.yaml`에서 찾음.
- 오래된 백업은 개수로 제한한다. etcd-backup-restore의 두 방식 중 하나다: `gardener/etcd-backup-restore@fc3c4a2:docs/usage/garbage_collection.md`.

## 3. 백업

`deploy/dev/kamaji/backup.yaml`. Kamaji처럼 손으로 적용하고 Flux가 관리하지 않는다.

| 항목 | 값 | 이유 |
|---|---|---|
| 주기 | 6시간마다(0, 6, 12, 18시 30분 UTC) | 지금 데이터는 작다. DB 백업(18시 정각 UTC)과 겹치지 않는다 |
| 보관 | 최근 20개(5일) | 문제를 늦게 알아도 주말을 넘길 수 있다 |
| 볼륨 | `kamaji-etcd-backup` 10 GiB | Helm 밖에 있어 `helm uninstall kamaji`로 지워지지 않는다 |
| 단계 | 저장 → 검사(`etcdutl snapshot status`) → 압축해서 보관 | etcd 이미지에 셸이 없어 단계마다 컨테이너가 다르다 |
| 오래된 것 지우기 | 새 백업이 끝난 뒤에만 | 백업이 계속 실패해도 있던 것이 줄지 않는다 |
| 접속 | `kamaji-etcd-client-certs` | Kamaji가 etcd 관리에 쓰는 인증서다. 저장 단계에만 붙인다 |

크기: etcd 한도를 2 GiB로 두면(`values.yaml`의 `quotaBackendBytes`, 아직 적용 전) 최악의 경우 압축 전 40 GiB로 볼륨보다 크다. 스냅샷 하나가 500 MiB를 넘으면 볼륨이나 보관 수를 다시 정한다.

## 4. 되돌리기

절차는 `deploy/dev/kamaji/README.md`, Job은 `restore.yaml`이다.

1. 새 클러스터를 만들지 못하게 하고 Kamaji를 멈춘다.
2. etcd를 멈추고, 같은 볼륨의 다른 폴더에 복구한 뒤 바꿔 넣는다. 원래 데이터는 `member.lost`로 남긴다.
3. etcd와 Kamaji를 켜고 컨트롤 플레인 파드를 다시 시작한다.
4. 스냅샷 뒤에 만들거나 지운 클러스터를 정리한다(5절).

복구가 잘못되면 `undo-restore.yaml`로 `member.lost`를 제자리에 돌려놓는다. 파일이 없거나 깨졌을 때, 앞선 복구의 `member.lost`가 남아 있을 때는 복구 Job이 아무것도 바꾸지 않고 실패한다.

멈추는 것은 `kamaji-system`의 `kamaji`와 `kamaji-etcd`뿐이다. 관리 클러스터 자체의 etcd는 `kube-system`의 정적 파드이고 데이터는 컨트롤 플레인 노드의 `/var/lib/etcd`에 있어 겹치지 않는다(2026-12-27 00:01 KST, 140.99에서 조회).

되돌리는 동안 사용자 클러스터의 API는 멈춘다. 워커의 파드는 계속 돌 것으로 추정한다(확인하지 않음).

## 5. 제품 DB와 시점이 다를 때

아래의 "되돌린 뒤"는 모두 추정이다. 7절의 시험에서 확인한다.

| 스냅샷 뒤에 한 일 | 되돌린 뒤 | 처리 |
|---|---|---|
| 클러스터 만들기 | DB와 Kamaji에는 있고 etcd에는 데이터가 없다 | 지우고 다시 만든다 |
| 클러스터 지우기 | etcd에만 데이터와 계정이 남는다 | 남은 키, 계정, 역할을 지운다 |
| 워커 추가 | VM은 있는데 노드가 없다 | 저절로 바뀌지 않으면 워커 수를 줄였다 늘린다 |
| 버전 업그레이드 | 새 버전의 컨트롤 플레인이 옛 데이터를 읽는다 | 한 버전 차이는 될 것으로 본다 |

## 6. 보안

- 스냅샷에는 사용자 클러스터의 Secret이 들어 있다.

| 항목 | 내용 |
|---|---|
| 위치 | `kamaji-system`의 볼륨 `kamaji-etcd-backup`(NFS). etcd 원본도 같은 NFS에 있다. 저장소와 CI에는 두지 않는다 |
| 접근 | 파일은 소유자만 읽는다(0600). `kamaji-system`에 파드를 만들 수 있거나 그 NFS를 직접 마운트할 수 있으면 읽을 수 있다. NFS를 누가 마운트할 수 있는지는 확인하지 않았다 |
| 보관 | 최근 20개, 5일. 백업이 멈추면 지우는 것도 멈춘다. 시험 때 만든 백업은 시험이 끝나면 지운다 |
| 로그 | 파일 이름, 크기, 키 수만 찍는다. 내용은 찍지 않는다 |

- 다른 곳으로 복사하게 되면 암호화가 먼저다.
- 컨트롤 플레인의 인증서와 etcd 비밀번호는 관리 클러스터의 Secret에 있고 이 백업에 없다. 관리 클러스터가 살아 있으면 필요 없다.

## 7. 확인한 것과 남은 것

2026-12-26 23:51 KST, 로컬 podman, `quay.io/coreos/etcd:v3.6.12` 1개, TLS와 인증 켬:

- 스냅샷 → 압축 보관 → 값 변경 → 복구 → 폴더 바꿔치기 → 시작까지 되었다. 값은 스냅샷 때로 돌아왔다.
- 비밀번호로 접속하는 사용자는 자기 데이터를 읽고 썼고, 남의 데이터는 `permission denied`였다. 리비전은 4에서 1000000003이 되었다.
- 잘린 스냅샷은 검사 단계가 실패했다(종료 코드 2).
- 백업 25개가 있을 때 새 백업을 하면 최근 20개만 남았다.

2026-12-27 00:01 KST, 같은 환경에서 `backup.yaml`, `restore.yaml`, `undo-restore.yaml`의 명령과 스크립트를 그대로 꺼내 차례로 실행:

- 백업, 복구, 복구 취소가 되었다. 복구하면 백업 때 값이, 취소하면 복구 전 값이 나왔다.
- 파일 이름이 없을 때, 파일이 깨졌을 때, 두 번째 복구일 때는 실패했다. 앞의 두 경우에 기존 데이터가 그대로인 것을 확인했다.

세 매니페스트는 140.99에서 `--dry-run=server`만 통과했고, 실제로 만들지는 않았다. 사용자에게 열기 전에 140.99에서 할 일:

- [ ] 시작 전: 다른 사용자 클러스터가 없는지 확인(`kubectl get tenantcontrolplanes -A`). 있으면 하지 않는다
- [ ] `backup.yaml` 적용, 한 번 실행
- [ ] 시험 클러스터를 만들고 백업한 뒤 되돌리기. 노드가 다시 `Ready`가 되는지와 걸린 시간. 실패하면 `undo-restore.yaml`
- [ ] 끝나면 시험 클러스터, `member.lost`, 시험 백업 지우기
- [ ] 백업 실패를 알리는 방법. 지금은 `kubectl get jobs`로만 보인다
