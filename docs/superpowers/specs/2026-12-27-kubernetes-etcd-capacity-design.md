# 사용자 클러스터 하나가 etcd를 다 쓰는 문제

2026-12-27에 조사하고 "다"를 구현했다. 실제 클러스터에서는 아직 시험하지 않았다.

## 1. 문제

모든 사용자 클러스터가 etcd 하나를 같이 쓴다. 한 사용자가 ConfigMap 같은 것을 많이 만들어 etcd의 한도를 채우면 모든
클러스터에서 쓰기가 멈춘다.

- etcd의 한도는 DB 파일 전체에만 걸린다. 쓰기마다 `b.be.Size()+cost < b.maxBackendBytes`만 보고 접두사나 사용자는 보지
  않는다([etcd@90b034a:server/storage/quota.go:126](https://github.com/etcd-io/etcd/blob/90b034a02766ab83e425f9b79262311f508dba4e/server/storage/quota.go#L126), v3.6.12).
- 넘으면 `NOSPACE` 경보가 걸려 etcd 전체가 읽기와 삭제만 받는다. 공간을 되찾은 뒤에도 `etcdctl alarm disarm`을 하기 전에는
  쓰기를 거절하고, Kamaji는 이 경보를 풀지 않는다([kamaji@f03acf7:docs/content/guides/datastore-defragmentation.md](https://github.com/clastix/kamaji/blob/f03acf7145c411c1d606ef19303e6a24a57188b8/docs/content/guides/datastore-defragmentation.md)).
- 140.99의 지금 값: 한도 8 GiB, 볼륨 4 GiB, DB 4.4 MiB(`etcd_mvcc_db_total_size_in_bytes` 4575232, 사용자 클러스터 0개).
  한도가 볼륨보다 크다. `values.yaml`의 2 GiB는 아직 적용하지 않았다.

## 2. 방법

| 방법 | 다른 클러스터를 지키나 | 비용 |
|---|---|---|
| 가. 클러스터별 사용량을 재고 `writePermissions`로 쓰기를 막는다 | 아니다. 사용자가 풀 수 있다 | 사용량을 재는 코드 |
| 나. 큰 한도와 경보, 정기 조각 모음 | 아니다. 늦출 뿐이다 | 작다 |
| **다. 클러스터마다 etcd를 따로 둔다 (선택)** | 그렇다 | 클러스터마다 etcd 파드 하나와 볼륨 하나 |

**가를 쓰지 않는 까닭.** Kamaji는 `writePermissions`를 사용자 클러스터 안의 `ValidatingWebhookConfiguration`
`kamaji-write-permissions`로 건다([kamaji@f03acf7:controllers/soot/controllers/write_permissions.go](https://github.com/clastix/kamaji/blob/f03acf7145c411c1d606ef19303e6a24a57188b8/controllers/soot/controllers/write_permissions.go)).
쿠버네티스는 이 종류의 객체를 바꾸거나 지우는 요청을 웹훅에 묻지 않는다([kubernetes v1.37.0 rules.go:121](https://github.com/kubernetes/kubernetes/blob/v1.37.0/staging/src/k8s.io/apiserver/pkg/admission/plugin/webhook/predicates/rules/rules.go#L121)).
사용자는 관리자 kubeconfig를 받으므로 지울 수 있다. Kamaji가 다시 만들지만 그사이에는 쓰기가 된다. 또 이 웹훅은
`kube-system`을 빼놓아서, 거기에 만드는 것은 처음부터 막지 못한다. 실수로 채우는 것은 줄여도 일부러 채우는 것은 막지
못한다(코드로 확인, 실제로 해 보지는 않았다).

**다의 근거.**

- Kamaji가 지원한다. `DataStore`에 `exclusive: true`를 주면 한 클러스터만 쓰고, 두 번째 클러스터는 거절한다
  ([kamaji@f03acf7:internal/resources/datastore/datastore_multitenancy.go](https://github.com/clastix/kamaji/blob/f03acf7145c411c1d606ef19303e6a24a57188b8/internal/resources/datastore/datastore_multitenancy.go)).
  140.99에 설치된 CRD에도 `exclusive`가 있다.
- Gardener도 사용자 클러스터(shoot)의 컨트롤 플레인마다 `Etcd` 자원을 만들고 한도 8 GiB를 준다
  ([gardener@1332d9f:pkg/component/etcd/etcd/etcd.go:448](https://github.com/gardener/gardener/blob/1332d9f73ea8527d969537188e10ab0e7a41d587/pkg/component/etcd/etcd/etcd.go#L448)). 80%와 95%에서 경보를 낸다(같은 파일 766, 781줄).
- 전용이면 API 서버가 5분마다 직접 압축한다. 같이 쓰는 etcd에서는 `--etcd-compaction-interval=0`이라 이어 읽기 토큰이
  만료되지 않는다([kamaji@f03acf7:docs/content/concepts/datastore.md](https://github.com/clastix/kamaji/blob/f03acf7145c411c1d606ef19303e6a24a57188b8/docs/content/concepts/datastore.md)).
- 백업과 복구가 클러스터 하나씩 된다. 지금 준비한 복구는 모든 클러스터를 한꺼번에 되돌린다.

**한도.** 저장 128 MiB, 메모리는 etcd 768 MiB, API 서버 2 GiB, 컨트롤러 매니저 512 MiB다. 로컬(podman, arm64, etcd v3.6.12,
Kubernetes v1.36.0, 워커 없음)에서 API를 거쳐 가득 채우고, API 서버를 다시 시작하고, 전체 목록을 읽고, 전부 지워 보고 정했다
(2026-12-27). 메모리는 그동안 본 가장 큰 상주 메모리다.

| 저장 | 채운 것 | etcd | API 서버(한도) | 컨트롤러 매니저 | 결과 |
|---|---|---|---|---|---|
| 256 MiB | 900 KB ConfigMap 269개 | 523 MB | 2 GiB | 406 MB | 목록과 삭제에서 API 서버가 죽음. 그 뒤 etcd도 42번 다시 시작. 결국 지워짐 |
| 192 MiB | 900 KB ConfigMap 204개 | 442 MB | 1.87 GB (3 GiB) | 328 MB | 한 번에 됨 |
| 128 MiB | 900 KB ConfigMap 140개 | 358 MB | 1.57 GB (1.5 GiB) | 250 MB | 한 번에 되지만 한도에 닿음 |
| **128 MiB** | 900 KB ConfigMap 139개 | 360 MB | **1.35 GB (2 GiB)** | 230 MB | **한 번에 됨** |
| 128 MiB | 아주 작은 Event 약 36만 개 | 439 MB | 1.5 GiB | 40 MB | 나누지 않은 전체 목록에서 API 서버가 한 번 죽고 다시 뜸. 삭제는 요청마다 1분에 약 6만 개씩 됨 |

- **128 MiB로 충분한가.** 빈 클러스터는 0.3 MiB다. cert-manager, ingress-nginx, Argo CD, kube-prometheus-stack을 Helm으로 넣으면
  16.8 MiB, 마지막 것을 세 번 업그레이드하면 22.6 MiB다(파일 크기). 워커가 없어 파드와 이벤트가 더하는 양은 빠져 있다. 비교로,
  노드 3대에 KubeVirt와 Cilium을 얹은 140.99 자체는 73 MiB다(`apiserver_storage_size_bytes`, CRD 91개, 파드 68개, 이벤트 3,286개).
  그보다 큰 클러스터에는 모자랄 수 있다. 그때는 192 MiB와 API 서버 3 GiB로 올린다.
- **메모리 합계.** 한도의 합은 클러스터 하나에 약 3.4 GiB(스케줄러 128 MiB 포함), 다섯이면 약 17 GiB다. 위 실험의 가장 큰 값으로는
  하나에 약 2 GB, 다섯이면 약 10 GB다. 요청값은 낮게 둔다(etcd 96 MiB, API 서버 256 MiB, 컨트롤러 매니저 48 MiB). 02:04에 140.99의
  남은 메모리는 kvm1 28.8 GB, 7nzvkx 5.2 GB였다. 가득 찬 클러스터가 둘 이상 7nzvkx에 몰리면 그 노드가 모자랄 수 있다.
- **막지 못하는 것.** 아주 작은 ConfigMap 약 20만 개는 저장량이 59 MiB인데 API 서버가 1.5 GiB를 넘겨 한 번 죽었다. 객체마다 드는
  메모리가 저장된 크기보다 훨씬 크기 때문이다. 다시 떠서 정상이 됐지만, 일부러 하면 그 클러스터의 API가 계속 다시 시작할 수 있다.
  다른 클러스터에는 번지지 않고, 클러스터를 지우는 것도 된다.
- 처음 값(저장 512 MiB, 메모리 512 MiB·1 GiB·256 MiB)은 맞지 않았다. 리뷰에서 가득 차기 전에 etcd나 API 서버가 죽고 되살아나지
  못했다.
- **나중에 늘리기.** 한도는 만들 때 정해지고 있는 것은 고치지 않으므로, `etcdQuota`와 메모리 한도(`kamaji.go`), 화면의 `STORAGE_MIB`를
  올리면 새 클러스터에만 적용된다. 있는 클러스터까지 늘리려면 StatefulSet의 `--quota-backend-bytes`와 메모리, `TenantControlPlane`의
  메모리를 고치는 코드와 `statefulsets` update 권한이 더 필요하고, 그동안 etcd가 다시 시작해 API가 잠깐 멈춘다. 그때는 화면도 클러스터마다
  다른 값을 API에서 받아야 한다. 볼륨 2 GiB는 192 MiB까지 그대로 쓸 것으로 본다(추정).
- 디스크는 클러스터마다 2 GiB 볼륨을 요청한다. 실제 클러스터의 메모리와 만드는 시간은 시험 때 잰다.

## 3. 구현

- 만들기: Fjord API가 `fjord-kubernetes`에 StatefulSet `<id>-etcd`(1개)와 Service, 인증서 Secret, 볼륨을 만들고, 네임스페이스 없는
  `DataStore <id>`(`exclusive`)를 만든다. etcd가 준비된 뒤에 `TenantControlPlane`을 만든다. 이미 있는 것은 고치지 않는다.
- 인증서: 클러스터마다 CA를 따로 만든다. 유효 기간은 10년이고 갱신하지 않는다. CA의 키는 Kamaji가 API 서버의 인증서에 서명할 때
  쓰며 etcd 파드에는 넣지 않는다. etcd의 사용자 인증은 켜지 않는다. 그 클러스터의 인증서가 없으면 연결되지 않는다.
- 지우기: 컨트롤 플레인이 없어진 뒤 DataStore, StatefulSet, 볼륨을 지운다. Service와 Secret은 StatefulSet을 따라 없어진다. 모두 없어진
  것을 본 뒤 기록을 지운다.
- 죽은 etcd: Kamaji는 etcd 안을 치운 뒤에야 컨트롤 플레인을 놓아준다([kamaji@f03acf7:internal/resources/datastore/datastore_setup.go:145](https://github.com/clastix/kamaji/blob/f03acf7145c411c1d606ef19303e6a24a57188b8/internal/resources/datastore/datastore_setup.go#L145)).
  etcd가 뜨지 못하면 클러스터가 영영 지워지지 않는다. 그래서 지운 지 3분이 지나도 남아 있으면 etcd와 볼륨을 지우고 같은 이름의 빈
  etcd로 바꾼다. Kamaji는 치울 것이 없으면 넘어간다(같은 파일 211줄). 어차피 버릴 데이터다.
- 배치: etcd와 컨트롤 플레인은 노드에 나눠 뜨게 한다(`topologySpreadConstraints`, `ScheduleAnyway`). 자리가 한 노드에만 있으면 거기에
  뜬다. 컨트롤 플레인 노드는 `NoSchedule`이라 쓰지 않는다.
- 변경 기록: `--snapshot-count=100 --snapshot-catchup-entries=20`. 기본값은 최근 변경 5,000건 이상을 메모리에 두어, 메모리 한도 512 MiB에서
  900 KB 값을 292번 쓰자 메모리 한도로 죽었다(종료 코드 137). 뒤처진 멤버에게 줄 기록인데 멤버가 하나라 필요 없다
  ([etcd@90b034a:server/etcdserver/server.go:2280](https://github.com/etcd-io/etcd/blob/90b034a02766ab83e425f9b79262311f508dba4e/server/etcdserver/server.go#L2280)). 같이 쓰는 `kamaji-etcd`는 아직 기본값이다.
- 돌보기: 동기화 루프가 30초마다 etcd의 HTTP 인터페이스로 상태를 본다. 빈 자리가 한도의 1/4을 넘거나, 가득 찼는데 실제로 쓰는 양이
  90%보다 적으면 조각 모음을 하고 경보를 푼다. 압축은 etcd가 5분마다 스스로 한다. 그래서 지운 뒤 다시 쓸 수 있기까지 몇 분이 걸린다.
- 가득 찬 동안에는 워커를 만들거나 바꾸지 않는다. 노드의 상태 보고도 쓰기라 받아들여지지 않아 모두 고장으로 보이고, 새 워커도 합류하지
  못하기 때문이다. 업그레이드는 409 `KUBERNETES_STORAGE_FULL`로 거절한다.
- 화면: 80%를 넘거나(`storage`: `HIGH`) 가득 차면(`FULL`) 클러스터 상세에 알린다. etcd라는 말은 쓰지 않는다. 가득 차면 사용자가
  `kubectl`로 필요 없는 것을 지우고, 나머지는 위의 돌보기가 한다. 사용자가 따로 누를 것은 없다.
  가득 찼을 때 ConfigMap, Secret, Deployment는 지워지지만 네임스페이스와 파드는 거절된다. 이 둘은 지우기 전에 지우는 중이라고 적는 쓰기가
  먼저이기 때문으로 본다(로컬 API 서버 v1.36.0에서 확인, 2026-12-27). 그래서 화면은 ConfigMap과 Secret부터 지우라고 한다.
- 백업과 복구: 클러스터마다 한다(`2026-12-27-kubernetes-cluster-backup-design.md`). `feat/kubernetes-etcd-backup`은 합치지 않는다.
- 옮기기: 140.99에 사용자 클러스터가 없으므로 옮기는 코드는 없다. 옛 etcd를 쓰는 클러스터가 있어도 계속 동작한다.
- 돌보기는 컨트롤 플레인이 죽어 있을 때도 한다. 가득 찬 것이 까닭일 수 있다. 답하지 않는 etcd는 5초만 기다린다. 10분이 지나도
  뜨지 않는 etcd는 오류로 남긴다.
- 공용 `kamaji-etcd` 없애기: 새 클러스터는 쓰지 않는다. 최근 변경을 메모리에 두는 문제가 그대로 있으므로 남겨 둘 까닭이 없다.
  ① 전용 etcd의 실제 시험이 통과하고 ② `status.storage.dataStoreName`이 `default`인 클러스터가 0개인지 본 뒤 ③ `values.yaml`에
  `defaultDatastoreName: ""`와 `kamaji-etcd.deploy: false`를 넣어 다시 적용하고 ④ 남은 `DataStore default`와 볼륨을 지운다. 두 값은
  차트에 있다([controller.yaml:32](https://github.com/clastix/kamaji/blob/f03acf7145c411c1d606ef19303e6a24a57188b8/charts/kamaji/templates/controller.yaml#L32),
  [Chart.yaml:25](https://github.com/clastix/kamaji/blob/f03acf7145c411c1d606ef19303e6a24a57188b8/charts/kamaji/Chart.yaml#L25)). 아직 해 보지 않았다.
- 상태 포트 2381은 인증이 없다. 사용자 클러스터의 파드는 나가는 정책 때문에 닿지 못하지만, 관리 클러스터의 다른 파드는 닿는다. 나중에
  들어오는 정책으로 막을지 본다.
- 되돌릴 때: 옛 버전은 전용 etcd를 모른다. 있는 클러스터는 계속 쓸 수 있지만, 옛 버전에서 클러스터를 지우면 etcd와 볼륨, DataStore가
  남는다. 다시 올린 뒤에도 저절로 지워지지 않으니 `app.kubernetes.io/component=kubernetes-etcd` 라벨로 찾아 지운다.

## 4. 확인

로컬에서 확인한 것(2026-12-27):

- 인증을 켜지 않은 etcd에서 사용자와 역할을 만들고 권한을 줄 수 있다. Kamaji가 하는 일과 같은 요청이다.
- 우리 명령줄과 인증서로 띄운 etcd를 채우고, 지우고, 되살리는 것(`TestKeepEtcdForReal`). 인증서가 없으면 들어가지 못한다.
- 512 MiB가 가득 찬 etcd의 조각 모음에 6.5초가 걸렸다(지우기 전).
- 140.99의 서버 dry-run이 StatefulSet과 DataStore를 받는다.

실제 클러스터에서 확인할 것(`TestKubernetesStorageFull`, 5는 `TestKubernetesDeadStorage`. 워커 VM이 필요 없다):

1. Kamaji가 전용 etcd로 컨트롤 플레인을 만드는지, 만드는 시간이 얼마나 느는지.
2. 한 클러스터를 끝까지 채울 때 API 서버가 죽지 않는지, 그동안 다른 클러스터의 쓰기가 되는지.
3. 지운 뒤 저절로 돌아오는지, 얼마나 걸리는지.
4. 클러스터를 지우면 DataStore와 볼륨까지 없어지는지.
5. etcd가 뜨지 못하는 클러스터와 etcd가 볼륨째 없어진 클러스터를 지울 때, 빈 것으로 바꾼 뒤 Kamaji가 실제로 놓아주는지.
