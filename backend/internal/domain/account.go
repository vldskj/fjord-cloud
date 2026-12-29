package domain

import (
	"errors"
	"regexp"
	"time"
	"unicode/utf8"
)

const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

var (
	ErrInvalidUserID    = errors.New("user id must be 2-32 lowercase letters, digits or hyphens and start with a letter or digit")
	ErrInvalidProjectID = errors.New("project id must be up to 20 lowercase letters or digits, start with a letter, and not be \"public\"")
	ErrInvalidPassword  = errors.New("password must have at least 10 characters and at most 72 bytes")
)

type ProjectRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// User is an account. Admins use every project, so Projects says only where a user is a member.
type User struct {
	ID                 string       `json:"id"`
	DisplayName        string       `json:"displayName"`
	Role               string       `json:"role"`
	Disabled           bool         `json:"disabled"`
	MustChangePassword bool         `json:"mustChangePassword"`
	CreatedAt          time.Time    `json:"createdAt"`
	LastLoginAt        *time.Time   `json:"lastLoginAt"`
	Projects           []ProjectRef `json:"projects"`
}

func (u User) IsAdmin() bool { return u.Role == RoleAdmin }

// UserUpdate changes what is not nil.
type UserUpdate struct {
	DisplayName *string `json:"displayName"`
	Role        *string `json:"role"`
	Disabled    *bool   `json:"disabled"`
}

type ProjectSummary struct {
	Project
	MemberCount int `json:"memberCount"`
	// What the project's VMs, stopped ones too, containers and workers of Kubernetes clusters were given. Disks are
	// root disks and volumes.
	CPUMillis   int64 `json:"cpuMillis"`
	MemoryBytes int64 `json:"memoryBytes"`
	DiskBytes   int64 `json:"diskBytes"`
	// What it has of everything that can be limited, those three too, and the limits.
	ProjectUsage
	// Contents is what is in the project. One with anything in it is not deleted.
	Contents ProjectContents `json:"contents"`
}

// ProjectContents counts by kind what has to be deleted before a project is.
type ProjectContents struct {
	VMs                int `json:"vms"`
	Containers         int `json:"containers"`
	Volumes            int `json:"volumes"`
	Snapshots          int `json:"snapshots"`
	Backups            int `json:"backups"`
	Images             int `json:"images"`
	Networks           int `json:"networks"`
	LoadBalancers      int `json:"loadBalancers"`
	FloatingIPs        int `json:"floatingIps"`
	KubernetesClusters int `json:"kubernetesClusters"`
}

type ProjectMember struct {
	ID          string    `json:"id"`
	DisplayName string    `json:"displayName"`
	Disabled    bool      `json:"disabled"`
	AddedAt     time.Time `json:"addedAt"`
}

var (
	userID    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,31}$`)
	projectID = regexp.MustCompile(`^[a-z][a-z0-9]{0,19}$`)
)

func CheckUserID(id string) error {
	if !userID.MatchString(id) {
		return ErrInvalidUserID
	}
	return nil
}

// CheckProjectID allows no hyphen: the IDs of VMs and images are "<project>-<name>", so project a's "b-c" and
// project a-b's "c" would be the same. Public images take the prefix "public-"; image caches are named
// "image-<image ID>", Kubernetes clusters "k8s-<...>" and the platform's own objects "fjord-...", which the VMs,
// CD-ROMs and volumes of a project of that name would share. Only a new project is checked: one made before keeps
// its ID.
func CheckProjectID(id string) error {
	if !projectID.MatchString(id) || id == "public" || id == "image" || id == "k8s" || id == "fjord" {
		return ErrInvalidProjectID
	}
	return nil
}

// CheckPassword's upper limit is bcrypt's.
func CheckPassword(password string) error {
	if utf8.RuneCountInString(password) < 10 || len(password) > 72 {
		return ErrInvalidPassword
	}
	return nil
}
