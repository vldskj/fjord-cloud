package domain

import "time"

// AuditEntry is one thing somebody did or tried. It never holds what they sent, but for the values in Detail.
type AuditEntry struct {
	ID        int64     `json:"id"`
	At        time.Time `json:"at"`
	UserID    string    `json:"userId"` // empty for a login with an ID nobody has
	ProjectID string    `json:"projectId"`
	// ProjectName is the name the project had then. The store fills it in.
	ProjectName string `json:"projectName"`
	Action      string `json:"action"` // method and route, such as DELETE /api/v1/projects/{projectID}/vms/{vmID}
	TargetID    string `json:"targetId"`
	// TargetName is the name the target had then, before a change of it. It is empty when it is not known, and for what was refused.
	TargetName string `json:"targetName"`
	Status     int    `json:"status"` // 0 while it runs, and for good when its end could not be written
	ErrorCode  string `json:"errorCode"`
	Count      int    `json:"count"`
	// Detail is what a change was to, where the target alone does not say it, such as role:admin.
	Detail string `json:"detail"`
	// Result sums up Status and ErrorCode: ok, refused, failed, cancelled for a read its client left, or unknown without an end. The store fills it in.
	Result string `json:"result"`
}

// AuditFilter picks entries, newest first. Fields left empty pick all.
type AuditFilter struct {
	Before    int64 // only entries with a lower ID, for the page after
	Since     time.Time
	ProjectID string
	Result    string
	Search    string // in the user and the target, by ID or name
	Limit     int
}
