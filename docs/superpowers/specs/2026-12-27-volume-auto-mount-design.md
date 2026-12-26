# 볼륨 자동 포맷·마운트 설계

작성 2026-12-27. 기준 커밋 2b0cd01. 볼륨 설계가 "바로 다음 작업"으로 미룬 것이다(`docs/superpowers/specs/2026-12-23-volumes-design.md:31`).
진행은 CI/CD 세션이 전한 사용자 결정("권장안대로, 묻지 말고")에 따른다. 사용자가 이 설계를 직접 본 적은 없다.

## 1. 목적과 범위

- 가상 머신을 만들 때 함께 만드는 볼륨을 첫 부팅에서 포맷하고 `/mnt/<볼륨 이름>`에 마운트해, 사용자가 SSH로 들어가 `mkfs`와 `fstab`을 직접 하지 않게 한다.
- 대상: 이미지로 만드는 리눅스 가상 머신. cloud-init이 첫 부팅에 한 번 실행한다.
- 제외:
  - Windows 이미지와 ISO 설치 가상 머신: cloud-init 사용자 데이터를 넣지 않는다(`backend/internal/httpapi/router.go` VM 만들기의 `request.CloudInit = nil`, `backend/internal/kubevirt/manifest.go:116`). 화면에서 끄고 이유를 보인다.
  - 이미 있는 가상 머신에 나중에 붙이는 볼륨: cloud-init이 다시 돌지 않는다. 볼륨 상세에 명령을 안내한다.
  - 파일 시스템 고르기: ext4 하나. XFS는 이미지에 `mkfs.xfs`가 없을 수 있다(확인 못 함).

## 2. 다른 플랫폼 (원문 확인)

- DigitalOcean: 만들 때 "Automatically Format & Mount"/"Manually Format & Mount", Ext4 또는 XFS, `/mnt` 아래 `defaults,nofail,discard,noatime`
  ([만들기](https://docs.digitalocean.com/products/volumes/how-to/create/)). 처음 만들 때만 자동이고, 나중에 붙이면 직접 마운트한다
  ([마운트](https://docs.digitalocean.com/products/volumes/how-to/mount/)).
- Hetzner: automatic/manually, EXT4 또는 XFS, `/mnt/HC_Volume_<ID>`
  ([만들기](https://docs.hetzner.com/cloud/volumes/getting-started/creating-a-volume/), [개요](https://docs.hetzner.com/cloud/volumes/overview/)).
  데이터가 있는 볼륨을 어떻게 다루는지는 읽은 문서(만들기, 개요, [FAQ](https://docs.hetzner.com/cloud/volumes/faq/))에 없다.

## 3. 데이터가 있는 볼륨을 포맷하지 않는 방법 (먼저 리뷰받을 부분)

cloud-init의 `disk_setup`/`fs_setup`은 쓰지 않는다. 디스크 전체(`partition: none` 또는 번호)에 쓸 때 기존 파일 시스템의 라벨과 종류가 요청과 **모두** 같을 때만 건너뛰고,
하나라도 다르면 포맷하며 디스크면 `-F`를 붙인다
([cc_disk_setup.py mkfs](https://github.com/canonical/cloud-init/blob/f867763/cloudinit/config/cc_disk_setup.py#L1323-L1333),
[강제 옵션](https://github.com/canonical/cloud-init/blob/f867763/cloudinit/config/cc_disk_setup.py#L1436-L1439), 커밋 f867763, 읽기만 함).
다른 라벨의 ext4, XFS, 파티션 표가 있는 디스크가 지워질 수 있다.

대신 `backend/internal/kubevirt/volume_setup.go`의 셸 스크립트를 runcmd로 볼륨마다 한 번 실행한다. 인자는 디스크 경로, 마운트 지점, "새로 만든 빈 볼륨"인지(1/0).

1. 디스크는 이름(`/dev/sdb`)이 아니라 시리얼로 찾는다: `/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_<볼륨 시리얼>`
   (`backend/internal/kubevirt/volume.go:44-49`, KubeVirt v1.9.1에서 잰 경로). 30초 기다려도 없으면 아무것도 하지 않는다.
2. 포맷은 세 조건이 **모두** 맞을 때만 한다.
   - API가 "새로 만든 빈 볼륨"이라고 넘겼다(1). 스냅샷에서 만든 볼륨(`SourceSnapshotID`가 있음)은 0이다. 지금은 가상 머신을 만들 때 스냅샷 볼륨을 받지 않지만
     (`backend/internal/httpapi/volume_routes.go:68-69`), 나중에 받더라도 포맷하지 않는다.
   - `blkid -p`(저수준 탐색: 파일 시스템, 파티션 표, RAID, LVM 서명)의 종료 코드가 정확히 2("아무것도 못 찾음")다. 다른 값(0 찾음, 오류, busybox처럼 `-p`를 모르는 경우)이면 포맷하지 않는다.
     Alpine 3.20의 busybox `blkid -p`는 빈 장치에도 0을 돌려주어 포맷하지 않는 쪽으로 간다(2026-12-27 podman `alpine:3.20`에서 확인).
   - 디스크의 첫 1 MiB가 모두 0이다. 서명을 모르는 데이터도 지우지 않기 위한 두 번째 확인이다.
3. `mkfs.ext4`는 `-F` 없이, 입력을 `/dev/null`로 실행한다. mkfs가 스스로 무언가를 찾아 물으면 "아니오"가 되어 실패한다.
4. 마운트: `blkid`가 파일 시스템 종류를 읽을 때만 한다. 파티션 표만 있거나 아무것도 없으면 건너뛴다. `fstab`에 `<by-id 경로> <마운트 지점> <종류> defaults,nofail 0 2`를 한 번만 더한다.
   `nofail`이라 디스크가 없거나 마운트가 실패해도 부팅이 이어진다. 스크립트는 항상 0으로 끝나 cloud-init을 실패시키지 않는다.
5. 사용자 데이터의 "새 빈 볼륨"(1)은 처음 한 번만 사실이다. 스크립트는 그 디스크를 처음 볼 때, 포맷하기 **전에** 루트 디스크에 표시
   `/var/lib/fjord/volumes/<by-id 이름>`를 남기고, 표시가 있으면 다시는 포맷하지 않는다. 인스턴스 ID가 바뀌어 cloud-init이 다시 돌 때
   (KubeVirt에서 언제 바뀌는지는 확인 못 함), 사용자가 디스크를 지웠거나 첫 1 MiB 뒤에만 서명 없는 데이터를 두었더라도 지우지 않는다.
   표시를 먼저 남기므로 중간에 끊긴 포맷도 다시 하지 않는다(그 디스크는 마운트되지 않고, 사용자가 직접 포맷한다).
   표시가 없어도 파일 시스템이 있으면 포맷하지 않고, fstab 줄도 늘지 않는다.
   한계: 루트 디스크를 스냅샷으로 되돌리면 표시도 그 시점으로 돌아간다. 그때 cloud-init이 다시 돌고 디스크에 서명이 없으면
   (1 MiB 이후에만 데이터가 있는 경우) 포맷될 수 있다. 되돌리기는 cloud-init 상태도 함께 되돌리므로 다시 돌지 않을 것으로 추정한다.

시험(`backend/internal/kubevirt/volume_setup_test.go`, docker나 podman의 `ubuntu:24.04`에서 파일을 디스크 대신 씀, mount만 흉내):
빈 디스크는 포맷·마운트, 라벨이 다른 ext4와 데이터가 든 ext4는 UUID가 그대로이고 마운트만, MBR 파티션 표와 0이 아닌 바이트가 있는 디스크는 그대로 두고 마운트하지 않음,
없는 디스크는 건너뜀, 두 번 실행해도 UUID와 fstab 줄 수가 같음, 한 번 본 디스크를 지우고 1 MiB 뒤에 데이터를 둔 뒤 다시 실행해도 포맷하지 않고 데이터가 남음
(표시가 없던 때는 다시 포맷해 데이터가 사라지는 것을 먼저 확인함). 2026-12-27 로컬 podman에서 통과.

## 4. API

- `POST /projects/{id}/vms`에 `mountVolumes: true`. 새 볼륨이 있을 때만 의미가 있다.
- ISO 설치(`boot`)나 Windows 이미지에 `mountVolumes: true`면 400 `VOLUME_MOUNT_UNSUPPORTED`.
- `cloudInit`이 없으면 빈 설정으로 만든다(지금 화면은 이미지 VM에 늘 보낸다).
- 저장하지 않는다. 마운트 지점은 이름에서 정해지고(`/mnt/<이름>`), 실제로 마운트됐는지는 게스트 안의 일이라 API가 알지 못한다.

## 5. 140.99에서 확인할 것

Ubuntu 클라우드 이미지 VM으로: 만들 때 붙인 볼륨이 포맷되어 `/mnt/<이름>`에 마운트됨, 파일을 쓰고 재부팅한 뒤에도 마운트와 파일이 남음,
그 볼륨의 스냅샷으로 만든 볼륨을 다른 VM에 붙이면 데이터가 그대로임(나중에 붙이므로 스크립트가 돌지 않음). cirros에 cloud-init이 없다는 것은 추정이라 함께 본다.

## 6. 화면 (DESIGN.md를 따름)

- 가상 머신 만들기 5단계(볼륨) 카드에 체크박스 "새 볼륨을 포맷하고 마운트" 기본 켬. 볼륨마다 마운트 지점 `/mnt/<이름>`을 보인다.
- ISO 설치이거나 Windows 이미지면 끄고 이유를 보인다: "cloud-init을 쓰는 리눅스 이미지에서만 됩니다."
- 리눅스 이미지라도 cloud-init이 없을 수 있다(API가 알 수 없음). 힌트: "이미지에 cloud-init이 없으면 빈 디스크로 붙습니다."
- 볼륨 상세: 나중에 붙인 볼륨을 위한 명령 안내(빈 디스크인지 보고, 포맷하고, fstab에 nofail로 넣는 명령).
