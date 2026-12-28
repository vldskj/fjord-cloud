import type { Language } from "./i18n";

// What the audit log calls a method and route, in Korean and English. A test of the API fails when one is missing
// (TestScreenKnowsEveryAuditedRoute).
const names: Record<string, [ko: string, en: string]> = {
  // Written by scripts/lib/carry-over.sh.
  "database restore": ["데이터베이스 복구", "Database restore"],
  "POST /auth/login": ["로그인", "Log in"],
  "POST /auth/logout": ["로그아웃", "Log out"],
  "PUT /auth/password": ["비밀번호 바꾸기", "Change password"],
  "POST /key-pairs": ["키 페어 만들기", "Create key pair"],
  "DELETE /key-pairs/{keyPairID}": ["키 페어 삭제", "Delete key pair"],
  "POST /admin/users": ["사용자 만들기", "Create user"],
  "PATCH /admin/users/{userID}": ["사용자 수정", "Edit user"],
  "DELETE /admin/users/{userID}": ["사용자 삭제", "Delete user"],
  "POST /admin/users/{userID}/reset-password": ["비밀번호 초기화", "Reset password"],
  "POST /admin/projects": ["프로젝트 만들기", "Create project"],
  "PATCH /admin/projects/{projectID}": ["프로젝트 수정", "Edit project"],
  "DELETE /admin/projects/{projectID}": ["프로젝트 삭제", "Delete project"],
  "POST /admin/projects/{projectID}/members": ["멤버 추가", "Add members"],
  "DELETE /admin/projects/{projectID}/members/{userID}": ["멤버 제거", "Remove member"],
  "POST /admin/moves/{projectID}/{vmID}": ["가상 머신 옮기기", "Move virtual machine"],
  "DELETE /admin/moves/{projectID}/{vmID}": ["가상 머신 옮기기 취소", "Cancel moving virtual machine"],
  "POST /admin/machine-types": ["머신 타입 추가", "Add machine type"],
  "PATCH /admin/machine-types/{machineTypeID}": ["머신 타입 수정", "Edit machine type"],
  "PUT /admin/machine-types/custom": ["직접 입력 한도 수정", "Edit custom size limits"],
  "DELETE /admin/machine-types/{machineTypeID}": ["머신 타입 삭제", "Delete machine type"],
  "POST /admin/images": ["공용 이미지 등록", "Register public image"],
  "PUT /admin/images/{imageID}/upload": ["공용 이미지 업로드", "Upload public image"],
  "DELETE /admin/images/{imageID}": ["공용 이미지 삭제", "Delete public image"],
  "POST /projects/{projectID}/vms": ["가상 머신 만들기", "Create VM"],
  "DELETE /projects/{projectID}/vms/{vmID}": ["가상 머신 삭제", "Delete VM"],
  "POST /projects/{projectID}/vms/{vmID}/start": ["가상 머신 시작", "Start VM"],
  "POST /projects/{projectID}/vms/{vmID}/stop": ["가상 머신 중지", "Stop VM"],
  "POST /projects/{projectID}/vms/{vmID}/force-stop": ["가상 머신 강제 중지", "Force stop VM"],
  "POST /projects/{projectID}/vms/{vmID}/restart": ["가상 머신 다시 시작", "Restart VM"],
  "GET /projects/{projectID}/vms/{vmID}/console/stream": ["가상 머신 콘솔 연결", "Connect VM console"],
  "GET /projects/{projectID}/vms/{vmID}/vnc": ["가상 머신 화면 연결", "Connect VM screen"],
  "DELETE /projects/{projectID}/vms/{vmID}/cdroms/{index}": ["설치 CD 빼기", "Eject install CD"],
  "PUT /projects/{projectID}/vms/{vmID}/cdrom": ["ISO 넣기", "Insert ISO"],
  "DELETE /projects/{projectID}/vms/{vmID}/cdrom": ["ISO 빼기", "Eject ISO"],
  "PUT /projects/{projectID}/vms/{vmID}/security-groups": ["가상 머신 보안 그룹 변경", "Change VM security groups"],
  "POST /projects/{projectID}/vms/{vmID}/revert": ["루트 디스크 되돌리기", "Revert root disk"],
  "DELETE /projects/{projectID}/vms/{vmID}/revert": ["루트 디스크 되돌리기 취소", "Cancel root disk revert"],
  "POST /projects/{projectID}/containers": ["컨테이너 만들기", "Create container"],
  "DELETE /projects/{projectID}/containers/{containerID}": ["컨테이너 삭제", "Delete container"],
  "POST /projects/{projectID}/containers/{containerID}/start": ["컨테이너 시작", "Start container"],
  "POST /projects/{projectID}/containers/{containerID}/stop": ["컨테이너 중지", "Stop container"],
  "POST /projects/{projectID}/containers/{containerID}/restart": ["컨테이너 다시 시작", "Restart container"],
  "GET /projects/{projectID}/containers/{containerID}/console/stream": ["컨테이너 콘솔 연결", "Connect container console"],
  "PUT /projects/{projectID}/containers/{containerID}/image": ["컨테이너 이미지 변경", "Change container image"],
  "PUT /projects/{projectID}/containers/{containerID}/security-groups": ["컨테이너 보안 그룹 변경", "Change container security groups"],
  "POST /projects/{projectID}/images": ["이미지 등록", "Register image"],
  "PUT /projects/{projectID}/images/{imageID}/upload": ["이미지 업로드", "Upload image"],
  "DELETE /projects/{projectID}/images/{imageID}": ["이미지 삭제", "Delete image"],
  "POST /projects/{projectID}/kubernetes-clusters": ["클러스터 만들기", "Create cluster"],
  "PUT /projects/{projectID}/kubernetes-clusters/{clusterID}/version": ["클러스터 업그레이드", "Upgrade cluster"],
  "PUT /projects/{projectID}/kubernetes-clusters/{clusterID}/worker-count": ["워커 수 변경", "Change worker count"],
  "GET /projects/{projectID}/kubernetes-clusters/{clusterID}/kubeconfig": ["kubeconfig 받기", "Get kubeconfig"], // before each member had their own
  "POST /projects/{projectID}/kubernetes-clusters/{clusterID}/kubeconfig": ["kubeconfig 받기", "Get kubeconfig"],
  "DELETE /projects/{projectID}/kubernetes-clusters/{clusterID}/kubeconfigs": ["모든 kubeconfig 끊기", "Revoke all kubeconfigs"],
  "DELETE /projects/{projectID}/kubernetes-clusters/{clusterID}": ["클러스터 삭제", "Delete cluster"],
  "POST /projects/{projectID}/networks": ["VPC 만들기", "Create VPC"],
  "DELETE /projects/{projectID}/networks/{networkID}": ["VPC 삭제", "Delete VPC"],
  "POST /projects/{projectID}/networks/{networkID}/subnets": ["서브넷 만들기", "Create subnet"],
  "DELETE /projects/{projectID}/networks/{networkID}/subnets/{subnetID}": ["서브넷 삭제", "Delete subnet"],
  "POST /projects/{projectID}/security-groups": ["보안 그룹 만들기", "Create security group"],
  "DELETE /projects/{projectID}/security-groups/{groupID}": ["보안 그룹 삭제", "Delete security group"],
  "POST /projects/{projectID}/security-groups/{groupID}/rules": ["보안 그룹 규칙 추가", "Add security group rules"],
  "POST /projects/{projectID}/security-groups/{groupID}/rules/delete": ["보안 그룹 규칙 삭제", "Delete security group rules"],
  "DELETE /projects/{projectID}/security-groups/{groupID}/rules/{ruleID}": ["보안 그룹 규칙 삭제", "Delete security group rule"],
  "POST /projects/{projectID}/floating-ips": ["플로팅 IP 할당", "Allocate floating IP"],
  "DELETE /projects/{projectID}/floating-ips/{floatingIPID}": ["플로팅 IP 해제", "Release floating IP"],
  "PUT /projects/{projectID}/floating-ips/{floatingIPID}/target": ["플로팅 IP 연결", "Attach floating IP"],
  "DELETE /projects/{projectID}/floating-ips/{floatingIPID}/target": ["플로팅 IP 연결 끊기", "Detach floating IP"],
  "POST /projects/{projectID}/load-balancers": ["로드 밸런서 만들기", "Create load balancer"],
  "PUT /projects/{projectID}/load-balancers/{loadBalancerID}/listeners": ["리스너 변경", "Change listeners"],
  "DELETE /projects/{projectID}/load-balancers/{loadBalancerID}": ["로드 밸런서 삭제", "Delete load balancer"],
  "POST /projects/{projectID}/volumes": ["볼륨 만들기", "Create volume"],
  "POST /projects/{projectID}/volumes/{volumeID}/attach": ["볼륨 붙이기", "Attach volume"],
  "POST /projects/{projectID}/volumes/{volumeID}/detach": ["볼륨 떼기", "Detach volume"],
  "DELETE /projects/{projectID}/volumes/{volumeID}": ["볼륨 삭제", "Delete volume"],
  "POST /projects/{projectID}/volumes/{volumeID}/revert": ["볼륨 되돌리기", "Revert volume"],
  "DELETE /projects/{projectID}/volumes/{volumeID}/revert": ["볼륨 되돌리기 취소", "Cancel volume revert"],
  "POST /projects/{projectID}/snapshots": ["스냅샷 만들기", "Create snapshot"],
  "DELETE /projects/{projectID}/snapshots/{snapshotID}": ["스냅샷 삭제", "Delete snapshot"],
};

// auditAction names what was done. Of what only reads the log has the refused ones, and those need no names of their own.
export function auditAction(action: string, language: Language): string {
  const name = names[action.replace("/api/v1", "")];
  if (name) {
    return name[language === "ko" ? 0 : 1];
  }
  if (action.startsWith("GET ")) {
    return language === "ko" ? "조회" : "Read";
  }
  return action;
}
