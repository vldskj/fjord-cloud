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

대신 `backend/internal/kubevirt/volume_setup.go`의 셸 스크립트를 runcmd로 볼륨마다 실행한다. 인자는 디스크 경로, 마운트 지점, "API가 빈 볼륨으로 만들었는지"(1/0),
포맷해도 되는 기간(유닉스 초, 시작과 끝).

1. 디스크는 이름(`/dev/sdb`)이 아니라 시리얼로 찾는다: `/dev/disk/by-id/scsi-0QEMU_QEMU_HARDDISK_<볼륨 시리얼>`
   (`backend/internal/kubevirt/volume.go:44-49`, KubeVirt v1.9.1에서 잰 경로). 30초 기다려도 없으면 아무것도 하지 않는다.
2. 포맷은 다음이 **모두** 맞을 때만 한다. 어느 확인이든 실패하면 포맷하지 않는 쪽으로 간다.
   - API가 빈 볼륨으로 만들었다(1). 스냅샷에서 만든 볼륨(`SourceSnapshotID`가 있음)은 0이다. 지금은 가상 머신을 만들 때 스냅샷 볼륨을 받지 않지만
     (`backend/internal/httpapi/volume_routes.go:68-69`), 나중에 받더라도 포맷하지 않는다.
   - 지금이 포맷 기간 안이다. 기간은 API가 사용자 데이터를 쓴 시각의 10분 전부터 1시간 뒤까지다. 사용자 데이터의 "빈 볼륨"은 처음 한 번만 사실인데,
     값은 사용자 데이터에 계속 남는다. 기간이 지나면 cloud-init이 다시 돌아도(cloud-init clean, 인스턴스 ID 변경, 루트 디스크 되돌리기, 그 디스크를 다른 VM에서
     쓴 뒤) 포맷하지 않는다. VM 시계가 과거면 기간 앞이라 포맷하지 않는다. 10분은 VM 시계가 조금 늦는 경우의 여유다.
     1시간은 첫 부팅에 충분하다고 본다(140.99의 VM은 만든 뒤 15~60초 안에 Running이었다, 2026-12-26~27 e2e). 큰 이미지 복사로 첫 부팅이 1시간을 넘기면
     볼륨은 빈 채로 붙고 사용자가 직접 포맷한다. 잃는 것은 편의뿐이다.
   - 그 디스크를 처음 본다. 처음 볼 때 무엇이든 하기 **전에** 루트 디스크에 표시(`/var/lib/fjord/volumes/<by-id 이름>`)를 남기고, 표시가 있으면 다시 포맷하지 않는다.
     기간 안에 cloud-init이 다시 도는 경우를 막는다.
   - `blkid -p`(저수준 탐색: 파일 시스템, 파티션 표, RAID, LVM, 스왑 서명)의 종료 코드가 정확히 2("아무것도 못 찾음")다. 0이나 오류, busybox처럼 `-p`를 모르는 경우는
     포맷하지 않는다. Alpine 3.20의 busybox `blkid -p`는 빈 장치에도 0을 돌려준다(2026-12-27 podman `alpine:3.20`에서 확인).
   - 첫 1 MiB가 0바이트 1048576개로 읽힌다: `head -c 1048576 | tr -dc '\000' | wc -c`가 정확히 1048576이어야 한다. 읽기 오류면 head가 일찍 끝나 그보다 적게 센다.
     0이 아닌 바이트를 세던 처음 방식은 읽기 오류를 "0바이트, 비어 있음"으로 보았다(리뷰 18번). cmp는 쓰지 않는다. rockylinux:9 컨테이너 이미지에 cmp가 없어 새 볼륨도 포맷되지 않았다(리뷰 26번).
     head, tr, wc는 coreutils라 어느 이미지에나 있다고 본다. 실제 Rocky 클라우드 이미지는 받아 보지 않았다.
3. `mkfs.ext4`는 `-F` 없이, 입력을 `/dev/null`로 실행한다. mkfs가 스스로 무언가를 찾아 물으면 "아니오"가 되어 실패한다.
4. mkfs가 끝나기 전에 VM이 꺼지면: 표시가 이미 있어 다시 포맷하지 않는다. 파일 시스템이 없거나 깨져 있어 마운트하지 않는다(종류를 못 읽으면 건너뜀). 볼륨은 빈 디스크처럼
   보이고, 사용자는 볼륨 상세의 안내대로 직접 포맷한다. 자동으로 다시 포맷하면 그 사이 사용자가 쓴 데이터를 지울 수 있어 하지 않는다.
5. 마운트
   - `blkid -p -u filesystem`이 종류를 읽을 때만 한다. 파티션 표만 있거나, RAID·LVM 멤버나 스왑이면 건너뛴다.
   - fstab에는 `# fjord volume` 줄 다음에 `<by-id 경로> <마운트 지점> auto defaults,nofail 0 0`을 넣는다. 넣기 전에 같은 마운트 지점이나 같은 장치를 가리키는 **우리 줄**
     (표시 줄 바로 다음 줄)만 지운다. VM으로 만든 이미지로 새 VM을 만들면 옛 VM의 줄이 따라오는데, 그 줄이 사라진 장치를 가리킨다. 사용자가 직접 넣은 줄은 두지만,
     같은 마운트 지점을 쓰면 둘이 겹친다(한계).
   - 종류는 `auto`, 여섯째 칸(fsck)은 0이다. 스냅샷에서 만든 볼륨처럼 종류를 미리 모르는 디스크도 있고, 부팅 때 fsck가 실패하면 마운트도 하지 않기 때문이다.
     대신 부팅 때 fsck를 하지 않는다.
   - fstab은 같은 폴더의 사본(`cp -p`로 권한을 지킴)에 쓰고 sync한 뒤 mv로 바꾼다. 사본을 끝까지 쓰지 못하면 사본을 지우고 원본을 둔다.
     제자리에 다시 쓰면 원본을 먼저 비우므로, 거의 찬 루트 디스크에서 반쯤 쓰인 fstab이 남았다(4 MiB tmpfs 시험에서 재현, 리뷰 26번).
   - 지금 마운트할 때는 fstab이 아니라 장치를 직접 준다(`mount <장치> <지점>`).
   - 마운트 지점은 `chattr +i`라 볼륨을 지운 뒤 root도 지우지 못한다. 볼륨 탭 안내에 `sudo chattr -i /mnt/<이름>`을 먼저 하라고 적었다.
   - `nofail`이라 디스크가 없거나 마운트가 실패해도 부팅이 이어진다. 마운트 전에 빈 마운트 지점에 `chattr +i`를 걸어, 마운트되지 않았을 때 그 자리에 쓴 것이
     루트 디스크에 쌓이지 않게 한다. 실패는 무시한다. rootless podman에서는 `chattr +i`가 권한 부족으로 실패했고, 그 위에 마운트는 됐다(2026-12-27).
     실제로 쓰기를 막는지는 140.99의 Ubuntu VM에서 확인한다.
   - 스크립트는 항상 0으로 끝나 cloud-init을 실패시키지 않는다.

시험(`backend/internal/kubevirt/volume_setup_test.go`, docker나 podman의 `ubuntu:24.04`, 파일을 디스크 대신 쓰고 mount는 흉내):
- 빈 디스크는 포맷·마운트. 라벨이 다른 ext4와 데이터가 든 ext4는 UUID가 그대로이고 마운트만. MBR 파티션 표, 0이 아닌 바이트가 있는 디스크, 스왑 서명은 그대로이고 마운트 안 함.
  없는 디스크는 건너뜀.
- 1 MiB 뒤에만 데이터가 있는 디스크: 이미 본 디스크, 기간이 지난 실행, 시계가 기간 앞인 실행, 스냅샷 볼륨(0)이면 포맷하지 않고 데이터가 남음.
  처음 보는 새 볼륨이면 포맷한다(API가 빈 볼륨으로 만들었고, 스크립트가 서명 없는 데이터를 구별하지 못함).
- 읽을 수 없는 디스크와 cmp가 없는 환경은 포맷하지 않음.
- 옛 우리 줄이 같은 마운트 지점을 가리키면 바꾸고, 사용자의 줄은 두며, 두 번 실행해도 줄이 하나.
- 새 시험 셋(기간·표시, 읽기 오류, fstab)은 이전 스크립트(7ba66ce)에서 실패하는 것을 확인했다. 2026-12-27 로컬 podman에서 모두 통과.

## 4. API

- `POST /projects/{id}/vms`에 `mountVolumes: true`. 새 볼륨이 있을 때만 의미가 있다.
- ISO 설치(`boot`)나 Windows 이미지에 `mountVolumes: true`면 400 `VOLUME_MOUNT_UNSUPPORTED`.
- `cloudInit`이 없으면 빈 설정으로 만든다(지금 화면은 이미지 VM에 늘 보낸다).
- 저장하지 않는다. 마운트 지점은 이름에서 정해지고(`/mnt/<이름>`), 실제로 마운트됐는지는 게스트 안의 일이라 API가 알지 못한다.

## 5. 140.99에서 확인할 것

Ubuntu 클라우드 이미지 VM으로: 만들 때 붙인 볼륨이 포맷되어 `/mnt/<이름>`에 마운트됨, 파일을 쓰고 재부팅한 뒤에도 마운트와 파일이 남음,
그 볼륨의 스냅샷으로 만든 볼륨을 다른 VM에 붙이면 데이터가 그대로임(나중에 붙이므로 스크립트가 돌지 않음). cirros에 cloud-init이 없다는 것은 추정이라 함께 본다.
볼륨을 떼고 재부팅한 뒤 `/mnt/<이름>`에 쓰기가 거절되는지(`chattr +i`)도 본다.

## 6. 화면 (DESIGN.md를 따름)

- 가상 머신 만들기 5단계: 새 볼륨이 하나라도 있으면 스위치 "포맷하고 /mnt/<볼륨 이름>에 마운트"를 보이고, 켜 둔다.
  ISO에서 설치하거나 Windows 이미지를 고르면 스위치를 끄고 잠그며, 아래에 "ISO 설치와 Windows 이미지는 자동으로 마운트하지 못합니다."를 보인다(못 하는 이유).
  cloud-init을 설명하는 문구는 넣지 않았다(DESIGN.md: 동작 원리는 쓰지 않음). 5단계 설명은 "빈 볼륨을 새로 만들어 붙입니다."로 줄였다.
- 볼륨 탭의 "새 볼륨 쓰는 방법" 부제: "만들 때 마운트를 골랐으면 /mnt/<볼륨 이름>에 있습니다. 나중에 붙였거나 첫 부팅이 1시간을 넘겨 df에 없으면 아래대로 한 번 하세요."
  기한을 넘겨 포맷되지 않은 볼륨과 mkfs 도중 꺼진 볼륨을 사용자가 알아보는 곳이다. 안내의 명령도 같은 /mnt/<이름>을 쓴다.
- 시험: `frontend/e2e/vm-create-screens.spec.ts` "new volumes are mounted at first boot unless the image cannot"(API는 흉내). 이전 화면에서 실패하는 것을 확인했다.
