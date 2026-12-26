# 사용자 클러스터 하나가 etcd를 다 쓰는 문제

조사와 제안이다. 구현하지 않았다. 확인일 2026-12-27.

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
| **다. 클러스터마다 etcd를 따로 둔다 (제안)** | 그렇다 | 클러스터마다 etcd 파드 하나와 볼륨 하나 |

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

**비용.** 지금 etcd 파드는 메모리 50 MiB를 쓴다(`kubectl top pod`, 사용자 클러스터 0개). 요청값 128 MiB로 잡으면 5개에
640 MiB다. 140.99의 노드 메모리는 cp 50%, worker 32%, kvm1 7%를 쓰고 있다(같은 때 `kubectl top nodes`).

## 3. 만드는 방법 (제안)

- Fjord API가 클러스터를 만들 때 `kamaji-system`에 StatefulSet(1개), headless Service, 볼륨, 인증서, `DataStore`를 만들고
  `TenantControlPlane`의 `dataStore`에 그 이름을 준다. 클러스터를 지우면 컨트롤 플레인이 없어진 뒤에 같이 지운다.
- 인증서는 이미 설치된 cert-manager로 클러스터마다 CA를 따로 만든다. 한 클러스터의 인증서로 다른 etcd에 들어갈 수 없다.
- 한도는 2 GiB, 볼륨은 4 GiB로 한다. `kvirt`는 NFS라 볼륨 크기가 실제로 막아 주지 않을 수 있으니(확인하지 않았다) etcd의
  한도가 막는 것이다.
- 조각 모음은 `DataStore`의 `defragmentation`으로 하루 한 번 한다. 하는 동안 그 클러스터의 API가 잠깐 멈춘다.
- 80%를 넘으면 클러스터 화면에 알린다. 다 차면 "저장 공간이 가득 찼습니다"와 지울 것을 알려 주고, 사용량이 내려가면 Fjord가
  조각 모음을 하고 경보를 푼다.
- 화면에 etcd라는 말은 쓰지 않는다. 새 메뉴나 입력도 없다.
- 백업 CronJob은 클러스터마다 하나로 바꾼다. 그래서 백업 브랜치는 이 결정 뒤에 합친다.
- 지금 있는 사용자 클러스터가 없으므로 옮기는 코드는 만들지 않는다. 기존 `default` DataStore는 비워 둔 채 남긴다.

## 4. 먼저 확인할 것

1. 인증을 켜지 않은 전용 etcd에서 Kamaji가 사용자와 역할을 만들 수 있는지. 안 되면 kamaji-etcd 차트처럼 만든 뒤 root 사용자를
   만들고 인증을 켜는 Job이 필요하다.
2. 한 클러스터를 한도까지 채웠을 때 다른 클러스터의 쓰기가 계속되는지. 한도를 작게(예: 64 MiB) 주고 시험한다.
3. 다 찬 뒤 사용자가 지우고, 조각 모음과 경보 해제로 돌아오는지.
4. 만드는 시간이 얼마나 느는지. 지금은 API가 준비되고 워커 하나까지 약 4분이다.
5. DataStore를 지울 때 finalizer(`kamaji.clastix.io/TenantControlPlane`)가 제때 풀리는지.

그때까지 할 수 있는 작은 조치: `values.yaml`의 한도 2 GiB를 140.99에 적용한다. etcd가 한 번 다시 시작하므로 차례에 한다.
