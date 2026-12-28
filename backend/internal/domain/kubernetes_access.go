package domain

import "time"

// KubeconfigLifetime is how long a member's kubeconfig works. A cluster gives no token for longer.
const KubeconfigLifetime = 90 * 24 * time.Hour

// KubernetesKubeconfig is what a member gets to use a cluster. Content is a secret.
type KubernetesKubeconfig struct {
	Content    []byte
	AccountUID string
	ExpiresAt  time.Time
}

// Why a member could not be shut out of a cluster.
const (
	// KubernetesAccessRefused: something its users put in the cluster refuses it, and will until they change it.
	KubernetesAccessRefused = "REFUSED"
	// KubernetesAccessUnreachable: the cluster did not do it for any other reason. It is tried again.
	KubernetesAccessUnreachable = "UNREACHABLE"
	// KubernetesAccessRestored: the cluster takes the change, and something in it puts the rights back.
	KubernetesAccessRestored = "RESTORED"
	// KubernetesAccessPending: it was not tried yet.
	KubernetesAccessPending = "PENDING"
)

type KubernetesAccessFailure struct {
	Reason string `json:"reason"`
	By     string `json:"by"` // the policy or webhook that refuses
}

// KubernetesAdminGrant is a binding in a cluster that makes somebody its administrator and is not Fjord's.
type KubernetesAdminGrant struct {
	Name     string   `json:"name"`
	Subjects []string `json:"subjects"`
}

// KubernetesAccessState is what became of a look at who can use a cluster.
type KubernetesAccessState struct {
	// Failures are by member; "" is the administrator's certificate, which nobody should have.
	Failures map[string]KubernetesAccessFailure
	Removed  []string
	// Strays are the names of accounts that went and that no member had.
	Strays []string
	// AdminClosed is set when the administrator's certificate has no rights now, and AdminWasOpen when it had until then.
	AdminClosed, AdminWasOpen bool
	// AccountsUnknown is set when there may be accounts that nobody should have.
	AccountsUnknown bool
	Others          []KubernetesAdminGrant
	// OthersUnknown is set when Others may lack some.
	OthersUnknown bool
}

// KubernetesClusterAccess is what a member is told about who can use a cluster.
type KubernetesClusterAccess struct {
	Mine *KubernetesOwnAccess `json:"mine"` // nil without a kubeconfig that works
	// Stuck are those who should not be able to use the cluster any more and still can.
	Stuck []KubernetesStuckAccess `json:"stuck"`
	// Unchecked is set when not all accounts could be looked through for ones that nobody should have.
	Unchecked bool `json:"unchecked"`
	// Removed are the names of accounts that no member had and that went a short time ago.
	Removed       []string               `json:"removed"`
	Admins        []KubernetesAdminGrant `json:"admins"`
	AdminsUnknown bool                   `json:"adminsUnknown"`
}

type KubernetesOwnAccess struct {
	ExpiresAt time.Time `json:"expiresAt"`
}

type KubernetesStuckAccess struct {
	UserID      string `json:"userId"` // empty for the administrator's certificate
	DisplayName string `json:"displayName"`
	KubernetesAccessFailure
}

// KubernetesAccess is a member's account in a cluster.
type KubernetesAccess struct {
	UserID      string
	DisplayName string
	AccountUID  string // empty when it has to go or is only being made
	ExpiresAt   time.Time
	Allowed     bool // the member may still use the cluster's project
}
