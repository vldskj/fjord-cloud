# 데이터베이스 복구

kvirt 클러스터(`deploy/kvirt`)의 데이터베이스를 백업 파일로 되돌리는 방법입니다.

## 먼저 알아 둘 것

- **실행 중인 API의 데이터베이스에 백업을 바로 넣지 마세요.** API는 클러스터를 데이터베이스에 맞춥니다. `psql`로 직접
  넣으면 오류가 나도 성공으로 끝나기도 합니다. 반드시 `scripts/restore-db.sh`를 씁니다.
- **사용자와 비밀번호도 백업한 때로 돌아갑니다.** 그 뒤에 만든 사용자는 없어집니다. 비밀번호, 정지, 삭제, 역할, 프로젝트
  멤버는 `finish`가 달라진 것을 보여 주고 어떻게 할지 묻습니다. 아래 "계정"을 보세요. 프로젝트와 한도도 백업한 때로 돌아갑니다.
- **모두 다시 로그인해야 합니다.** `start`가 백업에 있던 로그인을 지웁니다.
- 작업 기록은 이어집니다. `finish`가 백업 뒤의 기록을 옮기고 "데이터베이스 복구"를 한 줄 남깁니다.
- 클러스터에 있는 가상 머신과 디스크는 되돌아가지 않습니다. 백업 뒤에 만든 것은 클러스터에 남지만 콘솔에는 보이지
  않습니다.
- 데이터베이스에 API 말고 다른 접속이 있으면 시작하지 않습니다. 아래 "다른 접속"을 보세요.
- 볼륨 백업도 같습니다. 데이터베이스 백업 뒤에 만든 볼륨 백업은 백업 저장소(`fjord-backups` PVC)에 남지만 콘솔에는
  보이지 않습니다. 저장소의 `<프로젝트 ID>/<백업 ID>/backup.json`으로 찾을 수 있습니다(`docs/infra/backups.md`).
  콘솔에 실패로 보이는 백업이라도 파일은 온전할 수 있으니, 지우기 전에 저장소에서 확인하세요.
- 복구하는 동안 콘솔은 쓸 수 없습니다. 실행 중인 가상 머신은 계속 돌아갑니다.
- 남은 접속 때문에 복사가 안 되면(`source database is being accessed by other users`) `pg_stat_activity`에서 찾아
  `select pg_terminate_backend(<pid>)`로 끝냅니다. 데이터베이스 파드 안에서 `kill`은 쓰지 마세요. 서버 프로세스가 신호로
  끝나면 PostgreSQL이 모든 접속을 끊고 복구를 돌려, 그동안 API가 다시 시작합니다.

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
`vm_usage`와 `vm_usage_rounds`(가상 머신이 쓴 양), `host_usage`, `storage_usage`, `storage_readings`, `storage_answers`(호스트와 저장소가 쓴 양, 저장소의 응답)는 어느 백업에도 행이 없습니다. 복원한 뒤 그 전의 그래프는 비어 보입니다.

## 순서

`kubectl`이 클러스터에 닿는 곳에서 실행합니다. 다른 명령을 써야 하면 `FJORD_KUBECTL`에 적습니다. 저장소
안에서 실행해야 합니다. 지금 실행 중인 API가 `FJORD_READ_ONLY`를 모르는 옛 버전이면 클러스터를 바로 바꿔 버리므로, `start`는
그 커밋을 보고 거절합니다.

```bash
./scripts/restore-db.sh list                  # 백업 목록
./scripts/restore-db.sh start <파일 이름>     # 콘솔을 멈추고 백업을 넣은 뒤, API를 읽기 전용으로 켭니다
./scripts/restore-db.sh targets               # API가 클러스터에서 바꿀 것을 다시 봅니다
./scripts/restore-db.sh look                  # 데이터베이스를 고친 뒤, 바꿀 것을 처음부터 다시 찾습니다
./scripts/restore-db.sh disks                 # 데이터베이스와 클러스터의 디스크 번호가 다른 것을 봅니다
./scripts/restore-db.sh finish                # 바꿀 것을 바꾸게 하고 콘솔, 정기 백업, Flux를 다시 켭니다
```

`start`가 하는 일은 다음과 같습니다.

1. 데이터베이스 볼륨의 빈자리를 봅니다. 백업을 푼 것 두 벌이 들어갈 자리가 없으면 멈춥니다.
2. Flux와 정기 백업을 멈추고, 콘솔과 API를 끕니다.
3. 백업을 새 빈 데이터베이스에 한 번에 넣습니다. 오류가 하나라도 있으면 아무것도 바꾸지 않습니다.
4. 새 데이터베이스에서 로그인을 모두 지웁니다. 지금 데이터베이스의 이름을 `fjord_before_<시각>`으로 바꾸고, 새것을 `fjord`로 만듭니다.
5. `FJORD_READ_ONLY=on`으로 API만 켭니다. 콘솔은 꺼 둡니다. 이때 API는 다음과 같이 움직입니다.
   - 클러스터에 아무것도 쓰지 않고, 하려던 일을 `would ...`로 로그에 남깁니다.
   - 데이터베이스의 사본 `fjord_look`에서 일합니다. 복구한 데이터베이스는 그대로입니다.
   - 로그인 말고는 바꾸는 요청을 모두 거절합니다.
6. 바꿀 것의 목록과, 볼륨과 가상 머신마다 디스크 번호를 비교한 결과를 보여 줍니다. 1분 넘게 걸립니다.

`the list is complete`가 있어야 모든 작업이 한 번씩 돈 목록입니다. `the list is NOT complete`이면 뒤에 적힌 까닭을 해결하고
`look`으로 다시 만듭니다. API가 켜질 때 한 번 하는 작업(`network guards`, `security groups`)이 실패한 경우도 같습니다.
그 작업이 나중에 되더라도 `look`을 다시 해야 목록이 완전해집니다. `it is not tried again`이라고 적힌 것도 그렇습니다. `finish`는 묻기 전에 목록을 처음부터 다시 만들어 보여 주며, 목록이 완전할 때만 됩니다.
**`finish`를 시작한 뒤에는 SQL로 고치지 마세요.** 고친 것이 목록에 나오지 않은 채로 클러스터가 바뀝니다. 고칠 것이 보이면 묻는
말에 다른 것을 적어 그만두고, 고친 뒤 `finish`를 다시 합니다.

다음은 목록에 나오지 않습니다. `finish` 뒤에 이어서 일어납니다.

- 새로 만든 것이 켜지기를 기다렸다가 하는 일. 예를 들어 쿠버네티스 클러스터의 버전을 올린 다음에 하는 일입니다.
- 지운 것이 없어지기를 기다렸다가 하는 일. 예를 들어 삭제 중인 가상 머신이 꺼진 다음에 그 디스크를 지우는 일입니다.

### 다른 접속

PostgreSQL은 누가 접속해 있는 데이터베이스를 복사하거나 이름을 바꾸지 못합니다. 그래서 `start`, `look`, `finish`, `undo`는 무엇을
멈추기 전에 `fjord`와 사본 `fjord_look`(`undo`는 옛 데이터베이스도)에 붙은 접속을 봅니다. API가 아닌 것이 있으면 pid, 프로그램 이름,
시작 시각을 적고 아무것도 바꾸지 않은 채 끝납니다. 그 접속을 연 곳에서 닫거나, 백업(`pg_dump`)이면 끝나기를 기다렸다가 다시 합니다.
스크립트는 남의 접속을 끊지 않습니다. 복구가 되지 않아 콘솔만 다시 켜는 `finish`와, 이미 시작한 `finish`를 잇는 것은 접속이 있어도
됩니다.

닫을 곳이 없는 접속도 있습니다. 예를 들어 갑자기 없어진 API 파드의 접속입니다. 그 파드가 정말 없는지 보고, 그 pid만 끊습니다.

```bash
kubectl -n fjord-system exec deploy/fjord-postgres -- psql -U fjord -d postgres -c 'SELECT pg_terminate_backend(<pid>)'
```

파드 안에서 `kill`은 쓰지 마세요. PostgreSQL 전체가 다시 시작할 수 있습니다.

API를 끈 뒤에 새로 붙은 접속은 다음과 같이 다룹니다.

| 때 | 기다리는 시간 | 그래도 남아 있으면 |
|---|---|---|
| `start`가 이름을 바꿀 때 | 약 3분 | 데이터베이스는 원래 것입니다. `finish`로 콘솔을 켠 뒤 `start`를 처음부터 합니다. 넣어 둔 `fjord_restored_<시각>`은 나온 명령으로 지웁니다 |
| `undo`가 이름을 바꿀 때 | 약 3분 | 복구한 데이터베이스가 그대로 있습니다. 접속을 닫고 `undo`를 다시 합니다 |
| 읽기 전용 API가 사본을 만들 때 | 2분 | API가 켜지지 않습니다. 까닭이 나오면 접속을 닫고 `look`을 합니다 |
| `finish`가 사본을 지울 때 | 기다리지 않음 | 사본만 남고 `finish`는 끝까지 갑니다 |

API가 켜지지 않으면 스크립트가 파드의 상태, API의 마지막 로그, 데이터베이스에 붙은 접속을 보여 줍니다.

데이터베이스의 새 접속을 막는 방법(`ALLOW_CONNECTIONS false`)은 쓰지 않습니다. API가 켜질 때마다 먼저 백업하려고 접속해야 하고,
막은 채로 스크립트가 끊기면 API도 켜지지 못하기 때문입니다.

### `cannot be done`

확인은 했지만 필요한 것이 없거나 고장 나서 할 수 없는 일입니다. `finish`를 막지는 않으며, 읽었는지 한 번 더 묻습니다.

- **`not found`**: 백업 뒤에 지운 VPC, 서브넷, 로드 밸런서처럼 데이터베이스에만 있는 것입니다. SQL로 지우지 말고, `finish` 뒤에
  콘솔에서 평소처럼 삭제합니다. 로드 밸런서, 가상 머신, 컨테이너, 서브넷, VPC의 차례로 지웁니다. 지울 때까지 API는 1분마다 다시 해 보고
  실패를 로그에 남깁니다. 다른 것에는 영향이 없습니다.
- **`in the user's own cluster`**: 사용자의 쿠버네티스 클러스터가 응답하지 않습니다. 그 클러스터에서 무엇을 바꿀지는
  목록에 없습니다. `finish`를 하기 전에 그 프로젝트의 사용자에게 알립니다.

### 계정

`finish`는 콘솔을 켜기 전에, 복구하기 전과 계정이 다른 사용자를 ID로 보여 줍니다. 비밀번호 자체는 출력하지 않습니다.

- **`carry`**: 복구하기 전보다 많은 권한을 갖는 사람이 없게 합니다. 정지했거나 삭제한 사용자와, ID는 같지만 다른 때에 만든
  사용자는 정지하고, 비밀번호는 복구하기 전의
  것으로 바꾸고, 그때 없던 관리자 역할과 프로젝트 멤버는 뺍니다. 새로 주지는 않습니다. 보통 이것을 고릅니다.
- **`leave`**: 백업의 계정을 그대로 둡니다. 옛 데이터베이스의 계정 정보가 망가졌거나 남이 고쳤을 수 있으면 이것을 고르고
  사용자를 하나씩 확인하세요.

옛 데이터베이스가 없거나 읽을 수 없으면 비교할 수 없어 `leave`만 됩니다. `leave`를 골랐으면 `finish` 뒤에 바로 다음을 합니다.

1. 관리자로 로그인해 자기 비밀번호를 바꿉니다.
2. 관리자 > 사용자에서, 백업 뒤에 정지했거나 삭제한 사용자를 다시 정지합니다.
3. 백업 뒤에 비밀번호를 바꾼 사용자의 비밀번호를 초기화합니다.
4. 역할과 프로젝트 멤버를 확인합니다.

콘솔을 켜기 전에 정지해야 하면 `finish` 전에 SQL로 합니다.

```sql
UPDATE users SET disabled = true WHERE id = '<사용자 ID>';
```

### 작업 기록

백업 뒤의 기록을 옮기지 못해도 `finish`는 끝까지 갑니다. `The audit log since the backup could not be added`가 나오면
`fjord_before_<시각>`을 지우기 전에 따로 보관합니다. 작업 기록은 1년 동안 보관해야 합니다.

```bash
kubectl -n fjord-system exec deploy/fjord-postgres -- pg_dump -U fjord -t audit_logs 'fjord_before_<시각>' | gzip >audit_logs.sql.gz
```

## 목록 보는 법

`finish`를 하면 목록에 있는 일을 모두 합니다. **`would delete`로 나온 것은 영구히 지워집니다.** 지키고 싶은 것이 하나라도 있으면
먼저 처리하세요. 줄마다 종류, 클러스터에서의 이름, 우리가 붙인 표시(프로젝트와 ID)가 나오고, 바꾸는 줄에는 바뀌는 항목이 나옵니다.

| 나오는 것 | 뜻 | 지키려면 |
|---|---|---|
| `delete DataVolume image-...`, `delete PersistentVolumeClaim image-...` | 데이터베이스의 이미지와 맞지 않는 이미지 데이터 | 아래 1 |
| `delete DataVolume ...-volume...`, `...-rootdisk...`, `== disks` 아래의 줄 | 디스크 번호가 데이터베이스와 다릅니다 | **`finish` 전에 꼭** 아래 2 |
| `delete VirtualMachine ...` | 데이터베이스에 삭제 중이라고 적힌 가상 머신 | 아래 3 |
| `change SecurityGroup ...` | 규칙이 데이터베이스와 다릅니다. **닫아 둔 포트가 다시 열릴 수 있습니다** | 아래 4 |
| `delete SecurityGroup ...` | 데이터베이스에 없는 보안 그룹 | 콘솔에서 다시 만듭니다 |
| `IptablesEIP`, `IptablesFIPRule` | 플로팅 IP를 데이터베이스에 적힌 곳으로 다시 연결하거나 끊습니다 | 아래 5 |
| `delete Pod ...`, `create Pod ...` | 다시 시작하거나, 멈추거나, 다시 만들 컨테이너 | 안에 쓴 파일은 없어집니다. 다시 생긴 것은 콘솔에서 삭제합니다 |
| `change Subnet ...` | 서브넷의 차단 규칙과 예약한 주소 | 백업 뒤에 만든 것의 주소가 예약에서 빠집니다. 아래 "막지 못하는 것" |
| `delete Deployment ...`, `delete ConfigMap ...` | 삭제 중이던 로드 밸런서나 DNS 서버 | |

SQL은 `kubectl -n fjord-system exec -it deploy/fjord-postgres -- psql -U fjord -d fjord`로 실행합니다.

1. 이미지 데이터의 표시를 떼면 API가 건드리지 않습니다. 콘솔에는 보이지 않으니 나중에 직접 옮기거나 지워야 합니다.

   ```bash
   kubectl -n fjord-vms label pvc,datavolume <image-...> fjord-cloud.io/role-
   ```

2. `./scripts/restore-db.sh disks`가 데이터베이스의 디스크, 클러스터에 있는 디스크, 그것을 쓰는 가상 머신을 보여 줍니다.
   데이터베이스를 `used by VM`이 붙은 디스크에 맞춥니다. 디스크 이름 끝의 `-r<번호>`가 번호이고, 없으면 0입니다. 볼륨은 그 디스크를
   쓰는 가상 머신에 연결된 것으로도 적습니다.

   ```sql
   UPDATE virtual_machines SET root_disk_generation = <번호>, revert_disk = GREATEST(revert_disk, <번호>), reverting_to = NULL, revert_error = NULL
     WHERE id = '<가상 머신 ID>' AND status <> 'Deleting';
   UPDATE volumes v SET vm_id = m.id, disk_generation = <번호>, revert_disk = GREATEST(v.revert_disk, <번호>), reverting_to = NULL, revert_error = NULL
     FROM virtual_machines m WHERE m.id = '<가상 머신 ID>' AND m.project_id = v.project_id AND v.id = '<볼륨 ID>' AND (v.vm_id IS NULL OR v.vm_id = m.id);
   ```

   `UPDATE 0`이 나오면 기록이 없거나, 프로젝트가 다르거나, 다른 가상 머신에 연결되었다고 적힌 것입니다. 까닭을 알 때까지 `finish`를
   하지 마세요. 가상 머신 하나에 볼륨은 8개까지입니다. 데이터베이스에는 연결되었다고 적혔지만 가상 머신과 그 실행 중인 인스턴스가
   모두 쓰지 않는 볼륨은 연결을 지웁니다.

   ```sql
   UPDATE volumes SET vm_id = NULL WHERE id = '<볼륨 ID>';
   ```

   붙어 있지 않은 볼륨은 가장 큰 번호가 마지막으로 되돌린 디스크입니다. 확실하지 않으면 `finish`를 하지 말고 디스크를
   먼저 다른 곳에 복사하세요.

3. 새 가상 머신을 지키려면 삭제 표시를 지웁니다.

   ```sql
   UPDATE virtual_machines SET status = 'Provisioning' WHERE id = '<가상 머신 ID>';
   ```

   화면의 상태는 클러스터에서 읽으므로 곧 실제 상태로 보입니다.

4. 백업 뒤에 없앤 규칙을 데이터베이스에서도 지웁니다. 로그의 `security-group-id`가 보안 그룹의 ID입니다. `lb-`로 시작하면
   로드 밸런서이고, 허용 범위는 `load_balancer_listeners`에 있습니다.

   ```sql
   SELECT id, direction, protocol, port_min, port_max, remote_cidr, remote_group_id FROM security_group_rules WHERE security_group_id = '<보안 그룹 ID>';
   DELETE FROM security_group_rules WHERE id = '<규칙 ID>';
   ```

5. 다시 연결하면 안 되는 플로팅 IP는 연결을 지웁니다. 새 대상에는 `finish` 뒤에 콘솔에서 연결합니다.

   ```sql
   UPDATE floating_ips SET target_type = NULL, target_id = NULL, network_id = NULL, private_ip = NULL, ovn_name = NULL WHERE address = '<주소>';
   ```

SQL을 실행한 뒤에는 `psql`을 닫고 `./scripts/restore-db.sh look`으로 목록을 새로 만들어, 빠졌는지 확인합니다. API는 켜질 때 만든
사본을 보고 있어서 그 전에는 목록이 바뀌지 않습니다.

`finish` 뒤에도 `disks`를 다시 실행합니다. 어느 것이 맞는지 분명하지 않은 디스크는 API가 남겨 둘 수 있으니, 확인하고 필요 없는
것은 직접 지웁니다.

## 잘못됐을 때

- **`start`가 중간에 멈췄을 때**: `the database from before is ...`가 나오기 전이면 데이터베이스는 그대로입니다. `finish`를
  하면 원래대로 켜집니다. 그 줄이 나온 뒤라면 `finish`가 거절됩니다. 복구를 이어서 하려면 `look`을, 그만두려면 `undo`를 합니다.
  쓰지 않은 `fjord_restored_<시각>` 데이터베이스가 남을 수 있으니 아래처럼 지웁니다.
- **`finish`가 중간에 멈췄을 때**: 이미 클러스터를 바꾸기 시작했을 수 있습니다. `finish`를 다시 하면 이어서 끝냅니다. 이때는
  `undo`, `look`, `targets`를 쓸 수 없습니다.
- **복구한 것이 원하던 때가 아닐 때**: `undo`를 하면 복구하기 전의 데이터베이스로 돌아갑니다. 이때도 API는 읽기 전용이니
  목록을 확인하고 `finish`를 합니다. `finish` 뒤에는 `undo`를 쓸 수 없습니다. 그때는 이미 지워진 것이 있을 수 있습니다.
- `is being accessed by other users`나 `connected to the database`가 나오면 다른 곳에서 데이터베이스에 접속해 있는 것입니다. 이름은
  바뀌지 않았습니다. 위의 "다른 접속"을 보세요.

복구가 끝나고 문제가 없으면 옛 데이터베이스를 지워 공간을 비웁니다. 지우면 `undo`로 돌아갈 수 없습니다.

```bash
kubectl -n fjord-system exec deploy/fjord-postgres -- psql -U fjord -d postgres -c 'DROP DATABASE "fjord_before_<시각>"'
```

## 막지 못하는 것

- 백업 뒤에 만든 로드 밸런서, 컨테이너, 가상 머신은 지워지지 않지만 콘솔에서 관리할 수도 없습니다. `kubectl`로 정리해야
  합니다. 새로 만드는 것이 이들의 주소를 다시 받아 겹칠 수 있습니다.
- 사용자의 쿠버네티스 클러스터에서 버전을 올리거나 워커를 더하는 일은 여러 단계입니다. 목록에는 첫 단계만 나옵니다. 이 경우는
  시험하지 않았습니다.
