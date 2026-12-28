package httpapi

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"log"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/vldskj/fjord-cloud/backend/internal/domain"
	storepkg "github.com/vldskj/fjord-cloud/backend/internal/store"
)

type AuditStore interface {
	// StartAudit writes what is about to happen, so that it is known also when the API dies on the way.
	StartAudit(ctx context.Context, entry domain.AuditEntry) (int64, error)
	FinishAudit(ctx context.Context, id int64, end domain.AuditEntry) error
	// CountAudit writes something that is over. The same again within a minute only raises the count.
	CountAudit(ctx context.Context, entry domain.AuditEntry) error
	// AuditName is the name of what a parameter of a route is the ID of, or empty.
	AuditName(ctx context.Context, projectID, param, id string) (string, error)
	ListAudit(ctx context.Context, filter domain.AuditFilter) ([]domain.AuditEntry, error)
}

const (
	auditTimeout = 5 * time.Second
	// auditNameTimeout is short, as the request waits for it.
	auditNameTimeout = 500 * time.Millisecond
	// auditMaxName is how many characters of a name are kept.
	auditMaxName = 100
	// auditMaxAnswer is how much of an answer is looked at for its ID or error code.
	auditMaxAnswer = 64 << 10
	// auditMaxDetail is how many characters of a detail are kept.
	auditMaxDetail = 1000
	auditPage      = 50
	// auditLeft is the status of a read its client left before the answer, or that ended as the API stops.
	auditLeft = 499
)

// audited serves a request of somebody logged in and writes it to the audit log when it is a change, lets them in
// somewhere, or is something they may not read. A log that cannot be written does not stop the request.
func (a *accounts) audited(w http.ResponseWriter, r *http.Request, user domain.User, serve http.HandlerFunc) {
	if a.options.Audit == nil {
		serve(w, r)
		return
	}
	entry, targets, ok := a.auditEntry(r)
	if !ok {
		serve(w, r)
		return
	}
	entry.UserID = user.ID
	answer := &auditedWriter{ResponseWriter: w}
	// Without the request's end: the result counts also when the browser is gone.
	ctx := context.WithoutCancel(r.Context())
	if readsOnly(r) && !letsIn(entry.Action) {
		serve(answer, r)
		_, _, entry.ErrorCode = answer.read()
		if entry.ErrorCode == "ADMIN_REQUIRED" || entry.ErrorCode == "PROJECT_NOT_FOUND" {
			entry.Status = answer.status
			a.countAudit(ctx, entry)
		}
		return
	}

	starting, cancel := context.WithTimeout(ctx, auditTimeout)
	id, err := a.options.Audit.StartAudit(starting, entry)
	cancel()
	if err != nil {
		log.Printf("audit %s by %s: %v", entry.Action, entry.UserID, err)
	} else {
		answer.name = func() string { return a.auditName(ctx, entry.ProjectID, targets) }
	}
	serve(answer, r)
	if err != nil {
		return
	}
	made, name, code := answer.read()
	made = cmp.Or(made, answer.target)
	entry.Status, entry.ErrorCode, entry.Detail = answer.statusOrOK(), code, answer.detail
	// The answer then only says that the read was cut off. A refusal stays one: leaving must not hide it. A change goes
	// on without its client, so its answer is what happened.
	if readsOnly(r) && r.Context().Err() != nil && (entry.Status >= 500 || entry.Status == http.StatusNotFound && code != "PROJECT_NOT_FOUND") {
		entry.Status = auditLeft
	}
	entry.TargetName = answer.targetName
	if entry.TargetID == "" {
		entry.TargetID, entry.TargetName = made, cmp.Or(name, answer.targetName)
	} else if answer.status == http.StatusCreated && made != "" {
		if name != "" {
			entry.TargetName = cmp.Or(entry.TargetName, entry.TargetID) + "/" + name
		}
		entry.TargetID += "/" + made // a subnet in its VPC
	}
	// Nor does the log tell a name to go with what somebody may not do.
	if entry.Status == http.StatusUnauthorized || entry.Status == http.StatusForbidden || entry.Status == http.StatusTooManyRequests || code == "PROJECT_NOT_FOUND" {
		entry.TargetName = ""
	}
	ending, cancel := context.WithTimeout(ctx, auditTimeout)
	defer cancel()
	if err := a.options.Audit.FinishAudit(ending, id, entry); err != nil {
		log.Printf("audit end of %s by %s: %v", entry.Action, entry.UserID, err)
	}
}

// auditLogin serves a login and writes how it went. An ID nobody has is left out: it may be a password typed into the
// wrong field, and made-up ones would fill the log.
func (a *accounts) auditLogin(w http.ResponseWriter, r *http.Request, serve http.HandlerFunc) {
	if a.options.Audit == nil || r.Method != http.MethodPost {
		serve(w, r)
		return
	}
	// One byte more than allowed, so that a body that is too long still is.
	body, _ := io.ReadAll(io.LimitReader(r.Body, accountMaxBody+1))
	r.Body = io.NopCloser(bytes.NewReader(body))
	answer := &auditedWriter{ResponseWriter: w}
	serve(answer, r)

	entry := domain.AuditEntry{Action: "POST /api/v1/auth/login", Status: answer.statusOrOK()}
	_, _, entry.ErrorCode = answer.read()
	ctx := context.WithoutCancel(r.Context())
	var request struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(body, &request) == nil && domain.CheckUserID(request.ID) == nil {
		reading, cancel := context.WithTimeout(ctx, auditTimeout)
		if user, _, err := a.store.GetLogin(reading, request.ID); err == nil {
			entry.UserID = user.ID
		}
		cancel()
	}
	a.countAudit(ctx, entry)
}

func (a *accounts) countAudit(ctx context.Context, entry domain.AuditEntry) {
	ctx, cancel := context.WithTimeout(ctx, auditTimeout)
	defer cancel()
	if err := a.options.Audit.CountAudit(ctx, entry); err != nil {
		log.Printf("audit %s by %s: %v", entry.Action, entry.UserID, err)
	}
}

// auditParam is a parameter of a route, and the ID there.
type auditParam struct{ name, id string }

// auditName is the names of what a request is about. A name that is not known is the ID there, as "net" alone would
// say that a change to a subnet of it was to the VPC. When none is known it is empty.
func (a *accounts) auditName(ctx context.Context, projectID string, targets []auditParam) string {
	ctx, cancel := context.WithTimeout(ctx, auditNameTimeout)
	defer cancel()
	var names []string
	known := false
	for _, target := range targets {
		if _, named := storepkg.AuditNames[target.name]; !named {
			continue // the CD-ROM 0 of a VM
		}
		name, err := a.options.Audit.AuditName(ctx, projectID, target.name, target.id)
		if err != nil {
			log.Printf("audit: read the name of %s %q: %v", target.name, target.id, err)
		}
		name = plainName(name)
		known = known || name != ""
		names = append(names, cmp.Or(name, target.id))
	}
	if !known {
		return ""
	}
	return strings.Join(names, "/")
}

// plainName is a name as it can be shown in a line: what cannot be seen is left out, and the end of a long one.
func plainName(name string) string {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, name))
	return shortened(name, auditMaxName)
}

func shortened(text string, most int) string {
	if runes := []rune(text); len(runes) > most {
		return string(runes[:most-1]) + "…"
	}
	return text
}

// nameTarget reads the name of what a request is about, for the audit log. It is for right before a request is served
// that may be: a deleted thing has no name afterwards, and somebody who may not know of it gets their answer without
// anybody having looked.
func nameTarget(w http.ResponseWriter) {
	if audited := auditOf(w); audited != nil && audited.name != nil {
		audited.targetName = audited.name()
	}
}

// auditEntry says what a request is for, by the route it takes. It is false when there is no such route.
func (a *accounts) auditEntry(r *http.Request) (domain.AuditEntry, []auditParam, bool) {
	for _, handler := range []http.Handler{a.own, a.api} {
		routes, ok := handler.(chi.Routes)
		if !ok {
			continue
		}
		found := chi.NewRouteContext()
		if !routes.Match(found, r.Method, r.URL.Path) {
			continue
		}
		entry := domain.AuditEntry{Action: r.Method + " " + strings.TrimSuffix(found.RoutePattern(), "/")}
		var ids []string
		var targets []auditParam
		for i, key := range found.URLParams.Keys {
			switch key {
			case "*":
			case "projectID":
				entry.ProjectID = auditID(found.URLParams.Values[i])
			default:
				id := auditID(found.URLParams.Values[i])
				ids, targets = append(ids, id), append(targets, auditParam{key, id})
			}
		}
		entry.TargetID = strings.Join(ids, "/") // the CD-ROM 0 is of a VM
		return entry, targets, true
	}
	return domain.AuditEntry{}, nil, false
}

// letsIn says whether a request that only reads opens a machine or a cluster to who asks. TestEveryChangeIsAudited
// has the list too.
func letsIn(action string) bool {
	for _, end := range []string{"/console/stream", "/vnc", "/kubeconfig"} {
		if strings.HasSuffix(action, end) {
			return true
		}
	}
	return false
}

// auditID is an ID from a path as the database can take it. Anybody logged in can write anything there.
func auditID(id string) string {
	id = strings.ReplaceAll(strings.ToValidUTF8(id, ""), "\x00", "")
	return id[:min(len(id), 200)]
}

func readsOnly(r *http.Request) bool {
	return r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions
}

// auditedWriter remembers the status of an answer, and its start when it may hold an ID or an error code. An answer
// can hold a password too, so only those two are taken out of it, and the name of what was made.
type auditedWriter struct {
	http.ResponseWriter
	status int
	start  []byte
	target string
	detail string
	// name reads the name of what the request is about; nil when the log does not have it.
	name       func() string
	targetName string
}

// auditOf finds the log's writer in w, which other writers may have been put around, as for members; nil when the
// request is not in the log.
func auditOf(w http.ResponseWriter) *auditedWriter {
	for {
		if audited, ok := w.(*auditedWriter); ok {
			return audited
		}
		inner, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		w = inner.Unwrap()
	}
}

// auditTarget says what a request was about when neither its path nor its answer does. It must be known to exist, as
// anything can be written in a body.
func auditTarget(w http.ResponseWriter, id string) {
	if audited := auditOf(w); audited != nil {
		audited.target = id
	}
}

// auditName says the name of what a request was about, for a handler that has checked whose it is.
func auditName(w http.ResponseWriter, name string) {
	if audited := auditOf(w); audited != nil {
		audited.targetName = plainName(name)
	}
}

// auditDetail says what a change was to, after what was said before. Like auditTarget it takes only what has been checked, and never a secret.
func auditDetail(w http.ResponseWriter, detail ...string) {
	if audited := auditOf(w); audited != nil {
		audited.detail = shortened(strings.TrimSpace(audited.detail+" "+strings.Join(detail, " ")), auditMaxDetail)
	}
}

// detailName is a name for a detail. The screen takes details apart at spaces, so those in a name do not break it.
func detailName(name string) string { return strings.ReplaceAll(plainName(name), " ", "\u00a0") }

// listAudit answers with a page of the log, and whether there is more after it.
func (a *accounts) listAudit(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	filter := domain.AuditFilter{ProjectID: query.Get("projectId"), Result: query.Get("result"), Search: strings.TrimSpace(query.Get("q")), Limit: auditPage + 1}
	var badBefore, badSince error
	if before := query.Get("before"); before != "" {
		filter.Before, badBefore = strconv.ParseInt(before, 10, 64)
	}
	if since := query.Get("since"); since != "" {
		filter.Since, badSince = time.Parse(time.RFC3339, since)
	}
	if badBefore != nil || filter.Before < 0 || badSince != nil || !slices.Contains([]string{"", "ok", "refused", "failed", "cancelled"}, filter.Result) {
		writeError(w, http.StatusBadRequest, "INVALID_AUDIT_FILTER", "before is an entry's id, since a time, and result ok, refused, failed or cancelled")
		return
	}
	// What the database cannot take is in no entry either.
	filter.ProjectID, filter.Search = auditID(filter.ProjectID), auditID(filter.Search)
	entries, err := a.options.Audit.ListAudit(r.Context(), filter)
	if err != nil {
		accountsUnavailable(w, "list the audit log", err)
		return
	}
	more := len(entries) > auditPage
	if more {
		entries = entries[:auditPage]
	}
	if entries == nil {
		entries = []domain.AuditEntry{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{"entries": entries, "more": more}})
}

func (w *auditedWriter) WriteHeader(status int) {
	if w.status == 0 && (status >= 200 || status == http.StatusSwitchingProtocols) {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *auditedWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.status >= 400 || w.status == http.StatusCreated || w.status == http.StatusAccepted {
		w.start = append(w.start, b[:min(len(b), auditMaxAnswer-len(w.start))]...)
	}
	return w.ResponseWriter.Write(b)
}

// Hijack is for consoles, whose library asks for it by this name.
func (w *auditedWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffer, err := http.NewResponseController(w.ResponseWriter).Hijack()
	if err == nil {
		w.status = http.StatusSwitchingProtocols
	}
	return conn, buffer, err
}

// Unwrap lets http.ResponseController flush.
func (w *auditedWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *auditedWriter) statusOrOK() int {
	if w.status == 0 {
		return http.StatusOK // what net/http sends for a handler that wrote nothing
	}
	return w.status
}

func (w *auditedWriter) read() (id, name, errorCode string) {
	var body struct {
		Data  json.RawMessage
		Error struct{ Code string }
	}
	if json.Unmarshal(w.start, &body) != nil {
		return "", "", ""
	}
	var made struct {
		ID      string
		Name    string
		Address string              // the name of a floating IP
		User    struct{ ID string } // a new user comes with their temporary password
	}
	_ = json.Unmarshal(body.Data, &made) // a list has none
	return cmp.Or(made.ID, made.User.ID), plainName(cmp.Or(made.Name, made.Address)), body.Error.Code
}
