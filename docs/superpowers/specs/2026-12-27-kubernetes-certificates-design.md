# 사용자 클러스터의 인증서: 언제 끝나고 누가 갱신하나

확인일 2026-12-27, 고친 날 2026-12-28. 우리 코드와 설치된 Kamaji 26.12.4-edge(커밋 `d0c5657`), Kubernetes v1.37의 원문을 읽었다. 실제 클러스터에서 갱신해 보지는 않았다.

## 1. 결론

- **1년 뒤 클러스터가 한꺼번에 멈추는 길은 찾지 못했다.** 1년짜리 인증서는 모두 만료 전에 저절로 갱신된다. 찾은 범위는 2절의 표에 있는
  인증서와 그 갱신 코드다.
- **갱신이 막히면 멈춘다.** Kamaji의 기본값은 만료 하루 전에 갱신을 시작한다. 그 하루 동안 Kamaji가 꺼져 있으면 그 클러스터의 API가 멈추고,
  Kamaji가 다시 켜져야 갱신된다. 여유를 30일로 넓힌다(3절).
- **10년짜리 둘은 사람이 갱신해야 한다.** etcd의 CA와 인증서는 아무도 갱신하지 않아, 끝나면 그 클러스터가 멈춘다. 클러스터의 CA는 그냥 두면
  Kamaji가 만료 30일 전에 묻지 않고 새로 만들고([ca_certificate.go][ca]), 그때 워커가 모두 떨어진다. 둘 다 그 전에 날을 잡아 한다.
  Fjord는 만료 1년 전부터 관리자에게 알린다(6절).
- **받아 둔 kubeconfig는 90일 뒤에 끝난다.** 멤버마다 따로 받는 토큰이고, 만료일은 클러스터 상세에 나온다.

## 2. 인증서마다

| 인증서 | 유효 기간 | 갱신 | 새것을 쓰게 되는 방법 |
|---|---|---|---|
| etcd의 CA, 서버·클라이언트 겸용 인증서 | 10년(`kubernetes_storage.go`의 `etcdCertificateLife`) | 없다 | - |
| API 서버가 etcd에 내는 인증서 | 10년([crypto.go:286][crypto]) | Kamaji | 컨트롤 플레인 파드를 새로 띄운다([deployment.go:156][rollout]) |
| 클러스터 CA, front-proxy CA | 10년([constants.go][kubeadm]) | 만료 30일 전에 Kamaji가 새로 만든다([ca_certificate.go][ca], [front_proxy_ca_certificate.go][fpca]) | 새 CA를 쓰려면 워커를 모두 바꾸고 kubeconfig를 다시 받아야 한다([문서][docs]) |
| API 서버, kubelet 접속용, front-proxy 인증서 | 1년([constants.go][kubeadm]) | Kamaji([수명 관리][lifecycle]) | 컨트롤 플레인 파드를 새로 띄운다([deployment.go][labels]) |
| controller-manager, scheduler의 kubeconfig | 1년 | Kamaji | 위와 같다 |
| 파드 로그와 `exec`이 지나는 통로(konnectivity) | API 서버의 인증서를 쓴다([konnectivity_server.go:63][tunnel]) | 위와 같다 | 통로 서버는 시작할 때만 인증서를 읽지만([server.go:409][proxy]) 같은 파드라 함께 새로 뜬다 |
| 관리자 kubeconfig | 1년 | Kamaji | Fjord만 쓰고, 쓸 때마다 Secret을 읽는다. 사용자에게는 주지 않는다 |
| 워커의 kubelet 클라이언트 인증서 | 1년([defaults.go:38][signer]) | kubelet이 유효 기간의 70~90%에서([certificate_manager.go:737][kubelet]). Kamaji가 켜고([uploadconfig.go:87][rotate]) 승인 규칙을 넣는다([bootstraptoken.go:39][approve]) | kubelet이 스스로 |
| Kamaji 웹훅과 공용 etcd | 90일 | cert-manager. 140.99에서 갱신 예정일이 만료보다 앞선 것을 봤다 | - |

갱신 시각은 클러스터를 만든 날에서 정해지므로, 만든 날이 다른 클러스터는 다른 날에 갱신된다.

**있었을 법한 함정.** kubeadm은 인증서의 시작일을 프로세스가 뜬 시각으로 적는다. 오래 켜 둔 Kamaji가 그대로 쓰면 1년 뒤에는 이미 끝난 인증서를
만들게 된다. 26.12.4-edge는 발급하는 시각으로 옮겨 적는다([certificates.go:162][issued]). Kamaji를 다른 버전으로 바꿀 때 이 고침이 있는지 본다.

## 3. 바꾸는 것

`deploy/dev/kamaji/values.yaml`에 `--certificate-expiration-deadline=720h`를 넣는다. Kamaji는 이 값으로 갱신 시작과 "아직 쓸 만한가"를 함께
판단한다([cmd.go][flag]). 10년짜리 클러스터 CA도 이 값을 따른다. Kamaji 문서의 예시 `7d`는 Go의 시간 형식이 아니어서 시간 단위로 적는다.

이미 설치된 Kamaji에는 `helm upgrade`가 있어야 적용된다. 140.99에는 전용 etcd를 시험할 차례에 함께 한다.

## 4. 갱신할 때 API가 끊기나

Kamaji는 새 파드가 준비된 뒤 옛 파드를 지운다(기본값 `maxSurge` 100%, `maxUnavailable` 0, [deployment.go:281][surge]). 그래서 새 연결은 끊기지 않고,
이어져 있던 연결(watch, 로그 보기, `exec`)은 한 번 끊길 것으로 본다. 추정이며 5절에서 잰다. 인증서마다 만든 시각이 몇 초씩 달라 파드가 두세 번
잇달아 새로 뜰 수 있다.

## 5. 140.99에서 볼 것

Secret에 `certs.kamaji.clastix.io/rotate=""`를 달면 1년을 기다리지 않고 갱신된다([문서][docs]). 시험 클러스터 하나에서만 한다.

- [ ] x509와 kubeconfig 모두 갱신하면서 API에 1초마다 요청해 실패한 시간을 잰다
- [ ] 갱신 뒤 워커가 Ready로 남는지, `kubectl logs`와 `exec`이 되는지, Fjord가 워커 수를 바꿀 수 있는지
- [ ] 720h로 바꾼 뒤 있던 클러스터의 인증서가 새로 만들어지지 않는지(아직 30일보다 많이 남았다)

## 6. 나중에

- **10년짜리의 알림(있음).** Fjord가 10분마다 etcd의 CA와 인증서, 클러스터 CA의 만료일을 읽는다. 클러스터 CA는 Kamaji가
  새로 만들기 시작하는 만료 30일 전을 기한으로 친다. 가장 이른 기한이 1년 안이면 클러스터 목록과 상세에
  관리자에게만 보이고, 하루에 한 번 로그에 남긴다. 한 시간 넘게 읽지 못하면 확인하지 못했다고 보인다. front-proxy CA는 읽지 않는다.
  클러스터 CA와 함께 만들어지고 기간이 같다.
- **10년짜리의 갱신.** etcd 것은 `upgrade-etcd.sh`에 선택지로 넣는다. etcd가 하나라 멈추고 CA와 인증서를 한 번에 바꾼다. 클러스터 CA는 날을 잡아
  돌리고 워커를 모두 바꾼다. 고장 난 워커를 바꾸는 일과 함께 만든다. 쿠버네티스를 여는 조건은 아니다.
- **갱신 실패를 알리기.** Kamaji는 인증서의 만료일을 지표로 낸다([collector_certificates.go][metrics]). 백업 실패 알림과 함께 한다.

[crypto]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/crypto/crypto.go#L286
[kubeadm]: https://github.com/kubernetes/kubernetes/blob/v1.37.4/cmd/kubeadm/app/constants/constants.go#L47-L50
[docs]: https://github.com/clastix/kamaji/blob/f03acf7145c411c1d606ef19303e6a24a57188b8/docs/content/guides/certs-lifecycle.md
[ca]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/resources/ca_certificate.go#L103-L125
[fpca]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/resources/front_proxy_ca_certificate.go#L96-L110
[rollout]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/builders/controlplane/deployment.go#L156-L162
[lifecycle]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/controllers/certificate_lifecycle_controller.go#L98-L114
[labels]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/builders/controlplane/deployment.go#L1232-L1239
[tunnel]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/builders/controlplane/konnectivity_server.go#L63
[proxy]: https://github.com/kubernetes-sigs/apiserver-network-proxy/blob/v0.37.0/cmd/server/app/server.go#L409
[signer]: https://github.com/kubernetes/kubernetes/blob/v1.37.0/pkg/controller/certificates/signer/config/v1alpha1/defaults.go#L38
[kubelet]: https://github.com/kubernetes/kubernetes/blob/v1.37.0/staging/src/k8s.io/client-go/util/certificate/certificate_manager.go#L737
[rotate]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/kubeadm/uploadconfig.go#L87
[approve]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/kubeadm/bootstraptoken.go#L39
[issued]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/kubeadm/certificates.go#L162
[flag]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/cmd/manager/cmd.go#L406
[surge]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/builders/controlplane/deployment.go#L281
[metrics]: https://github.com/clastix/kamaji/blob/d0c56578b9d77f9dd3071a24f685d554dba5a6ba/internal/metrics/collector_certificates.go
