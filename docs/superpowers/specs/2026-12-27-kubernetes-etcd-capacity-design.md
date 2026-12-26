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

**비용.** etcd v3.6.12를 메모리 한도 512 MiB로 로컬(podman)에서 쟀다(2026-12-27, 900 KB 값을 한도 512 MiB까지 씀).

| 때 | 상주 메모리 | DB |
|---|---|---|
| 비었을 때 | 28 MiB | 0 |
| 200번 쓴 뒤 | 366 MiB | 202 MiB |
| 가득 찼을 때(506번) | 208 MiB | 512 MiB |
| 가득 찬 채 다시 시작한 뒤 | 373 MiB | 512 MiB |

상주 메모리에는 되돌려 받을 수 있는 파일 캐시(DB를 mmap한 것)가 들어 있다. Go 힙은 6~123 MiB였다. 요청값은 96 MiB, 한도는
512 MiB다. 클러스터 5개면 요청이 480 MiB다. 디스크는 클러스터마다 2 GiB 볼륨을 요청한다. 실제 클러스터의 값과 만드는 시간은
시험 때 잰다.

## 3. 구현

- 만들기: Fjord API가 `fjord-kubernetes`에 StatefulSet `<id>-etcd`(1개)와 Service, 인증서 Secret, 볼륨을 만들고, 네임스페이스 없는
  `DataStore <id>`(`exclusive`)를 만든다. etcd가 준비된 뒤에 `TenantControlPlane`을 만든다. 이미 있는 것은 고치지 않는다.
- 인증서: 클러스터마다 CA를 따로 만든다. 유효 기간은 10년이고 갱신하지 않는다. CA의 키는 Kamaji가 API 서버의 인증서에 서명할 때
  쓰며 etcd 파드에는 넣지 않는다. etcd의 사용자 인증은 켜지 않는다. 그 클러스터의 인증서가 없으면 연결되지 않는다.
- 지우기: 컨트롤 플레인이 없어진 뒤 DataStore와 StatefulSet을 지운다. Service, Secret, 볼륨은 StatefulSet을 따라 없어진다. 모두 없어진
  것을 본 뒤 기록을 지운다.
- 한도: 512 MiB. API 서버는 저장된 것 대부분을 메모리에 두는데 그 한도가 1 GiB다. etcd의 한도를 2 GiB로 두면 etcd보다 API 서버가
  먼저 죽어 지울 수도 없을 것으로 본다(추정, 시험할 것).
- 변경 기록: `--snapshot-count=100 --snapshot-catchup-entries=20`. 기본값은 최근 변경 5,000건 이상을 메모리에 두어, 같은 실험에서 292번
  (약 250 MiB) 만에 메모리 한도로 죽었다(종료 코드 137). 뒤처진 멤버에게 줄 기록인데 멤버가 하나라 필요 없다
  ([etcd@90b034a:server/etcdserver/server.go:2280](https://github.com/etcd-io/etcd/blob/90b034a02766ab83e425f9b79262311f508dba4e/server/etcdserver/server.go#L2280)). 같이 쓰는 `kamaji-etcd`는 아직 기본값이다.
- 돌보기: 동기화 루프가 30초마다 etcd의 HTTP 인터페이스로 상태를 본다. 빈 자리가 한도의 1/4을 넘거나, 가득 찼는데 실제로 쓰는 양이
  90%보다 적으면 조각 모음을 하고 경보를 푼다. 압축은 etcd가 5분마다 스스로 한다. 그래서 지운 뒤 다시 쓸 수 있기까지 몇 분이 걸린다.
- 가득 찬 동안에는 워커를 만들거나 바꾸지 않는다. 노드의 상태 보고도 쓰기라 받아들여지지 않아 모두 고장으로 보이고, 새 워커도 합류하지
  못하기 때문이다. 업그레이드는 409 `KUBERNETES_STORAGE_FULL`로 거절한다.
- 화면: 80%를 넘거나(`storage`: `HIGH`) 가득 차면(`FULL`) 클러스터 상세에 알린다. etcd라는 말은 쓰지 않는다.
- 백업과 복구: 클러스터마다 하나로 바꾼다. 아직 하지 않았다. 그래서 `feat/kubernetes-etcd-backup`은 합치지 않는다.
- 옮기기: 140.99에 사용자 클러스터가 없으므로 옮기는 코드는 없다. 옛 etcd를 쓰는 클러스터가 있어도 계속 동작한다.
- 되돌릴 때: 옛 버전은 전용 etcd를 모른다. 있는 클러스터는 계속 쓸 수 있지만, 옛 버전에서 클러스터를 지우면 etcd와 볼륨, DataStore가
  남는다. 다시 올린 뒤에도 저절로 지워지지 않으니 `app.kubernetes.io/component=kubernetes-etcd` 라벨로 찾아 지운다.

## 4. 확인

로컬에서 확인한 것(2026-12-27):

- 인증을 켜지 않은 etcd에서 사용자와 역할을 만들고 권한을 줄 수 있다. Kamaji가 하는 일과 같은 요청이다.
- 우리 명령줄과 인증서로 띄운 etcd를 채우고, 지우고, 되살리는 것(`TestKeepEtcdForReal`). 인증서가 없으면 들어가지 못한다.
- 가득 찬 512 MiB의 조각 모음에 6.5초가 걸렸다(지우기 전).
- 140.99의 서버 dry-run이 StatefulSet과 DataStore를 받는다.

실제 클러스터에서 확인할 것(`TestKubernetesStorageFull`, 워커 VM이 필요 없다):

1. Kamaji가 전용 etcd로 컨트롤 플레인을 만드는지, 만드는 시간이 얼마나 느는지.
2. 한 클러스터를 끝까지 채울 때 API 서버가 죽지 않는지, 그동안 다른 클러스터의 쓰기가 되는지.
3. 지운 뒤 저절로 돌아오는지, 얼마나 걸리는지.
4. 클러스터를 지우면 DataStore와 볼륨까지 없어지는지.
