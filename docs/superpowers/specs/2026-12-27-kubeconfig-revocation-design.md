# 인증서 갱신과 kubeconfig 무효화

조사와 제안이다. 구현하지 않았다. 확인일 2026-12-27, 코드로 확인했고 실제 클러스터에서 해 보지는 않았다.

## 1. 지금 상태

- 사용자는 Kamaji가 만든 관리자 kubeconfig 하나를 모두 같이 받는다(`backend/internal/kubevirt/kamaji.go`의 `Kubeconfig`). 안에는 1년짜리
  클라이언트 인증서가 있다.
- Kamaji는 만료 하루 전에 이 인증서를 새로 만든다. 클러스터 CA는 10년이고 저절로 바꾸지 않는다
  ([kamaji@f03acf7:docs/content/guides/certs-lifecycle.md](https://github.com/clastix/kamaji/blob/f03acf7145c411c1d606ef19303e6a24a57188b8/docs/content/guides/certs-lifecycle.md)).
- 그래서 두 가지가 문제다.
  1. **만료를 모른다.** 받아 둔 파일은 1년 안에 끝난다. 만든 지 364일째에 받으면 하루 만에 끝날 수 있다. 화면은 날짜를 보여 주지 않는다.
  2. **끊을 수 없다.** 프로젝트에서 뺀 구성원이 받아 둔 파일은 만료될 때까지 쓸 수 있다. API 서버는 `--client-ca-file`의 CA가 서명한
     인증서면 받고, Kamaji가 넘기는 인자에 폐기 목록은 없다(`internal/builders/controlplane/deployment.go:576`). 관리자 kubeconfig를 새로
     만들어도 옛 인증서는 같은 CA가 서명한 것이라 계속 통한다. API 주소는 VPC 안에서만 닿으므로, 그 구성원이 VPC 안의 VM이나 다른
     통로를 가지고 있을 때 문제가 된다.

## 2. 다른 플랫폼

Gardener는 요청할 때마다 그 사용자 이름으로 짧은 클라이언트 인증서를 만들어 주고 저장하지 않는다. 유효 기간은 서버가 정한 최대치로
자른다([gardener@1332d9f:pkg/apiserver/registry/core/shoot/storage/kubeconfig.go](https://github.com/gardener/gardener/blob/1332d9f73ea8527d969537188e10ab0e7a41d587/pkg/apiserver/registry/core/shoot/storage/kubeconfig.go),
[docs/usage/shoot/shoot_access.md](https://github.com/gardener/gardener/blob/1332d9f73ea8527d969537188e10ab0e7a41d587/docs/usage/shoot/shoot_access.md)). 끊는 대신 빨리 끝나게 하는 방식이다.

## 3. 방법

| 방법 | 끊기 | 단점 |
|---|---|---|
| 가. 짧은 클라이언트 인증서(Gardener) | 못 끊는다. 만료를 기다린다 | 자주 다시 받아야 한다. CA의 키를 Fjord가 읽어야 한다 |
| **나. 사용자마다 ServiceAccount와 토큰 (제안)** | 바로 끊긴다 | 클러스터 안에 Fjord가 만든 계정이 보인다 |
| 다. CA 교체 | 모두 끊긴다 | 워커를 모두 다시 만들어야 하고 그동안 쓰지 못한다 |

**나의 근거.** 토큰을 확인할 때마다 API 서버는 ServiceAccount가 아직 있는지, UID가 같은지 본다. 토큰을 담은 Secret이 지워졌어도
거절한다([kubernetes v1.37.0 pkg/serviceaccount/claims.go:199](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/serviceaccount/claims.go#L199),
[legacy.go](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/serviceaccount/legacy.go)). API 서버가 인증 결과를 잠깐 기억하므로 실제로 끊기는
데 걸리는 시간은 시험에서 잰다.

**어느 방법도 못 막는 것.** 사용자는 클러스터의 관리자다. 빠지기 전에 다른 ServiceAccount를 만들거나, 인증서 요청(CSR)을 스스로 승인해
같은 CA가 서명한 인증서를 받아 둘 수 있다(`kubernetes.io/kube-apiserver-client` 서명자, [signer.go](https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/controller/certificates/signer/signer.go#L273)).
일부러 남긴 통로까지 끊으려면 클러스터 안을 정리하고 CA를 바꾸거나 클러스터를 새로 만들어야 한다. 화면에서 "모두 끊었다"고 말하면
안 된다.

## 4. 제안하는 동작

1. kubeconfig를 받으면 Fjord가 그 클러스터의 `kube-system`에 ServiceAccount `fjord-<사용자 ID>`와 `cluster-admin` 연결을 만들고, 그 토큰으로
   kubeconfig를 만들어 준다. 공용 관리자 인증서는 더 주지 않는다.
2. 프로젝트에서 구성원을 빼거나 사용자를 비활성화하면 그 프로젝트 클러스터들에서 그 ServiceAccount를 지운다. 클러스터가 응답하지 않으면
   동기화 루프가 될 때까지 다시 한다. "지워야 할 것"은 DB에 남긴다.
3. 클러스터 상세의 `kubeconfig 받기` 옆에 `다시 발급`을 둔다. 자기 것을 새로 만들고 옛것을 끊는다.
4. 토큰의 유효 기간은 1년으로 하고 받을 때 만료일을 보여 준다. 바로 끊을 수 있으므로 짧게 할 까닭이 적다.
5. 지금까지 준 공용 관리자 인증서는 끊을 수 없다. 기능을 사용자에게 열기 전에 바꾸는 것이 좋다. 140.99에는 사용자 클러스터가 없다.

사용자가 정할 것은 없다. 화면이 바뀌므로(3, 4) 시안을 먼저 캔버스에 올린다.

## 5. 갱신에서 확인할 것

- 공용 관리자 인증서를 Kamaji가 새로 만들 때 API 서버 파드가 다시 시작되는지, Fjord의 연결이 끊기지 않는지. Secret에
  `certs.kamaji.clastix.io/rotate`를 달면 1년을 기다리지 않고 볼 수 있다.
- 워커의 kubelet 인증서가 저절로 갱신되는지(`rotateCertificates`).
- 업그레이드하지 않고 1년 넘게 둔 클러스터가 계속 동작하는지는 시간을 당겨 볼 방법이 없어 위 두 가지로 대신한다.
