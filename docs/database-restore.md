# 데이터베이스 복구

kvirt 클러스터(`deploy/kvirt`)의 데이터베이스를 백업 파일로 되돌리는 방법입니다.

## 먼저 알아 둘 것

- **실행 중인 API의 데이터베이스에 백업을 바로 넣지 마세요.** API는 클러스터를 데이터베이스에 맞춥니다. `psql`로 직접
  넣으면 오류가 나도 성공으로 끝나기도 합니다. 반드시 `scripts/restore-db.sh`를 씁니다.
- **사용자와 비밀번호도 백업한 때로 돌아갑니다.** 그 뒤에 만든 사용자는 없어지고, 바꾼 비밀번호는 예전 것이 되고, 삭제하거나
  정지한 사용자는 되살아납니다. 프로젝트, 권한, 한도, 작업 기록도 같습니다.
- 클러스터에 있는 가상 머신과 디스크는 되돌아가지 않습니다. 백업 뒤에 만든 것은 클러스터에 남지만 콘솔에는 보이지
  않습니다.
- 복구하는 동안 콘솔은 쓸 수 없습니다. 실행 중인 가상 머신은 계속 돌아갑니다.

## 백업의 종류

| 파일 이름 | 만드는 때 | 보관 | 작업 기록 |
|---|---|---|---|
| `daily-<시각>.sql.gz` | 6시간마다(03, 09, 15, 21시 KST) | 최근 120개, 30일치 | 있음 |
| `before-start-<시각>.sql.gz` | API가 시작할 때마다 | 최근 30개 | 없음 |

이름의 시각은 UTC입니다. 백업은 데이터베이스와 같은 NFS 서버에 있어서 그 서버를 잃으면 함께 없어집니다. 마지막으로 성공한
정기 백업의 시각은 콘솔의 관리자 > 클러스터 화면에 `databaseBackup`으로 나옵니다. 13시간이 넘으면 경고가 됩니다.

## 복구 연습

백업이 실제로 들어가는지는 콘솔을 멈추지 않고 확인할 수 있습니다.

```bash
./scripts/restore-db.sh check <파일 이름>
```

백업을 따로 만든 데이터베이스에 넣어 표마다 행 수를 지금 것과 비교하고, 그 데이터베이스를 지웁니다. 실행 중인 데이터베이스는
읽기만 하고 백업의 내용은 출력하지 않습니다. 끝날 때까지 데이터베이스 볼륨에 백업을 푼 만큼 자리가 더 필요합니다.
최근 백업의 행 수가 지금과 비슷하면 됩니다. `-`는 한쪽에만 있는 표입니다. `before-start` 백업에는 작업 기록의 행이 없습니다.

## 순서

`kubectl`이 클러스터에 닿는 곳에서 실행합니다. 다른 명령을 써야 하면 `FJORD_KUBECTL`에 적습니다. 저장소
안에서 실행해야 합니다. 지금 실행 중인 API가 `FJORD_CLEANUP`을 모르는 옛 버전이면 바로 지워 버리므로, `start`는 그 커밋을 보고
거절합니다.

```bash
./scripts/restore-db.sh list                  # 백업 목록
./scripts/restore-db.sh start <파일 이름>     # 콘솔을 멈추고 백업을 넣은 뒤, 정리 작업을 끈 채 API를 켭니다
./scripts/restore-db.sh targets               # 정리 작업이 지울 대상을 다시 봅니다
./scripts/restore-db.sh disks                 # 데이터베이스와 클러스터의 디스크 번호가 다른 것을 봅니다
./scripts/restore-db.sh finish                # 정리 작업과 콘솔, 정기 백업, Flux를 다시 켭니다
```

`start`가 하는 일은 다음과 같습니다.

1. Flux와 정기 백업을 멈추고, 콘솔과 API를 끕니다.
2. 백업을 새 빈 데이터베이스에 한 번에 넣습니다. 오류가 하나라도 있으면 아무것도 바꾸지 않습니다.
3. 지금 데이터베이스의 이름을 `fjord_before_<시각>`으로 바꾸고, 새것을 `fjord`로 만듭니다.
4. `FJORD_CLEANUP=off`로 API만 켭니다. 이때 API는 지울 대상을 로그에만 남깁니다. 콘솔은 꺼 둡니다.
5. 지울 대상과, 볼륨과 가상 머신마다 디스크 번호를 비교한 결과를 보여 줍니다.

`looked at everything`이 있어야 목록이 완전합니다. `NOT everything could be looked at`이면 까닭을 해결하고 API를 다시 시작해
목록을 새로 받습니다.

## 목록 보는 법

`finish`를 하면 목록에 있는 것이 **모두 영구히 지워집니다.** 지키고 싶은 것이 하나라도 있으면 먼저 처리하세요.

| 나오는 것 | 뜻 | 지키려면 |
|---|---|---|
| `image data image-...`, `the data of image ...` | 데이터베이스의 이미지와 맞지 않는 이미지 데이터 | 아래 1 |
| `the unfinished upload of image ...` | 끝나지 않은 업로드 | 지워도 됩니다 |
| `== disks` 아래의 줄, `disk ...`, `root disk ...` | 디스크 번호가 데이터베이스와 다릅니다 | **`finish` 전에 꼭** 아래 2 |
| `... by ending its revert ...` | 스냅샷으로 되돌리는 중이라고 적혀 있습니다 | `finish` 전에 아래 2 |
| `VM ... marked as being deleted` | 삭제 중이라고 적힌 가상 머신 | 아래 3 |
| `the pod of container ...` | 다시 시작하거나 멈출 컨테이너 | 컨테이너 안에 쓴 파일은 없어집니다 |
| `security group ...`, `floating ip ...` | 데이터베이스에 없는 보안 그룹과 연결 | 콘솔에서 다시 만듭니다 |

SQL은 `kubectl -n fjord-system exec -it deploy/fjord-postgres -- psql -U fjord -d fjord`로 실행합니다.

1. 이미지 데이터의 표시를 떼면 정리 작업이 건드리지 않습니다. 콘솔에는 보이지 않으니 나중에 직접 옮기거나 지워야 합니다.

   ```bash
   kubectl -n fjord-vms label pvc,datavolume <image-...> fjord-cloud.io/role-
   ```

2. `./scripts/restore-db.sh disks`가 데이터베이스의 디스크, 클러스터에 있는 디스크, 그것을 쓰는 가상 머신을 보여 줍니다.
   데이터베이스를 `used by VM`이 붙은 디스크에 맞춥니다. 디스크 이름 끝의 `-r<번호>`가 번호이고, 없으면 0입니다.

   ```sql
   UPDATE volumes SET disk_generation = <번호>, revert_disk = <번호>, reverting_to = NULL WHERE id = '<볼륨 ID>';
   UPDATE virtual_machines SET root_disk_generation = <번호>, revert_disk = <번호>, reverting_to = NULL WHERE id = '<가상 머신 ID>';
   ```

   붙어 있지 않은 볼륨은 가장 큰 번호가 마지막으로 되돌린 디스크입니다. 확실하지 않으면 `finish`를 하지 말고 디스크를
   먼저 다른 곳에 복사하세요.

3. 새 가상 머신을 지키려면 삭제 표시를 지웁니다.

   ```sql
   UPDATE virtual_machines SET status = 'Provisioning' WHERE id = '<가상 머신 ID>';
   ```

   화면의 상태는 클러스터에서 읽으므로 곧 실제 상태로 보입니다.

2와 3을 고친 뒤에는 API를 다시 시작하고(`kubectl -n fjord-system rollout restart deploy/fjord-api`), `targets`로 목록에서
빠졌는지 확인합니다.

`finish` 뒤에도 `disks`를 다시 실행합니다. 어느 것이 맞는지 분명하지 않은 디스크는 API가 남겨 둘 수 있으니, 확인하고 필요 없는
것은 직접 지웁니다.

## 잘못됐을 때

- **`start`가 중간에 멈췄을 때**: `the database from before is ...`가 나오기 전이면 데이터베이스는 그대로입니다. `finish`를
  하면 원래대로 켜집니다. 그 줄이 나온 뒤라면 **`finish`를 하지 말고** `undo`를 합니다.
- **복구한 것이 원하던 때가 아닐 때**: `undo`를 하면 복구하기 전의 데이터베이스로 돌아갑니다. 이때도 정리 작업은 꺼진 채이니
  목록을 확인하고 `finish`를 합니다. `finish` 뒤에는 `undo`를 쓸 수 없습니다. 그때는 이미 지워진 것이 있을 수 있습니다.
- `is being accessed by other users`가 나오면 다른 곳에서 데이터베이스에 접속해 있는 것입니다. 이름은 바뀌지 않았습니다.
  접속을 끊고 `finish`를 한 뒤 처음부터 다시 합니다.

복구가 끝나고 문제가 없으면 옛 데이터베이스를 지워 공간을 비웁니다. 지우면 `undo`로 돌아갈 수 없습니다.

```bash
kubectl -n fjord-system exec deploy/fjord-postgres -- psql -U fjord -d postgres -c 'DROP DATABASE "fjord_before_<시각>"'
```

## 막지 못하는 것

- 백업 뒤에 만든 로드 밸런서, 컨테이너, 가상 머신은 지워지지 않지만 콘솔에서 관리할 수도 없습니다. `kubectl`로 정리해야
  합니다. 새로 만드는 것이 이들의 주소를 다시 받아 겹칠 수 있습니다.
- 정리 작업을 꺼도 API는 데이터베이스에 있는 것을 클러스터에 다시 씁니다. 백업 뒤에 바꾼 보안 그룹 규칙과 로드 밸런서
  설정은 API가 켜지는 즉시 백업한 때의 것으로 돌아갑니다.
- 사용자의 쿠버네티스 클러스터는 정리 작업이 꺼진 동안 그대로 두고, `finish` 뒤에 데이터베이스의 버전과 워커 수로
  맞춥니다. 무엇이 바뀔지는 목록에 나오지 않습니다. 이 경우는 시험하지 않았습니다.
