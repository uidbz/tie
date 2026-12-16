// Package auth provides the role-based access model shared by tie-triplestore and
// tie-filehost: read/write roles, per-request access classification, and HTTP
// Basic Auth resolution with constant-time password comparison.
//
// Passwords are stored in plaintext in each server's config (operator-managed
// secrecy); only the wire comparison is hardened. A Store is read-only after
// construction and safe for concurrent use.
package auth

import (
	"crypto/subtle"
	"fmt"
	"net/http"
	"strings"
)

// Role is an access tier. Roles are totally ordered (RoleNone < RoleRead <
// RoleWrite < RoleAdmin) and a higher role subsumes every lower one: write
// implies read, admin implies write. Compare roles with >=, never ==, so a
// higher tier keeps every right of the ones below it.
type Role int

const (
	RoleNone Role = iota
	RoleRead
	RoleWrite
	// RoleAdmin may manage a server (the filehost's /-/admin/ routes: disk
	// branches, stats, backup jobs) on top of everything a writer may do. It is
	// granted only to a named account, never to anonymous requests.
	RoleAdmin
)

// Access classifies a request by the tier it requires.
type Access int

const (
	AccessRead Access = iota
	AccessWrite
	AccessAdmin
)

// Allows reports whether a role is sufficient for an access level.
func (r Role) Allows(a Access) bool {
	switch a {
	case AccessRead:
		return r >= RoleRead
	case AccessWrite:
		return r >= RoleWrite
	case AccessAdmin:
		return r >= RoleAdmin
	default:
		return false
	}
}

// String names a role the way the config spells it.
func (r Role) String() string {
	switch r {
	case RoleNone:
		return "none"
	case RoleRead:
		return "read"
	case RoleWrite:
		return "write"
	case RoleAdmin:
		return "admin"
	default:
		return fmt.Sprintf("Role(%d)", int(r))
	}
}

// ParseUserRole parses a per-user Role config value. An empty string defaults to
// RoleWrite so accounts predating roles keep full read+write access; "admin" is
// opt-in only.
func ParseUserRole(s string) (Role, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "write", "readwrite", "rw":
		return RoleWrite, nil
	case "read", "readonly", "ro":
		return RoleRead, nil
	case "admin":
		return RoleAdmin, nil
	default:
		return RoleNone, fmt.Errorf("auth: invalid user role %q (want \"read\", \"write\" or \"admin\")", s)
	}
}

// ParseAnonAccess parses the AnonymousAccess config value — the role granted to a
// request that presents no valid credentials. An empty string returns def, the
// per-server default.
func ParseAnonAccess(s string, def Role) (Role, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return def, nil
	case "none":
		return RoleNone, nil
	case "read", "readonly", "ro":
		return RoleRead, nil
	case "write", "readwrite", "rw":
		return RoleWrite, nil
	case "admin":
		// Fail-safe: managing a server must always take a named account.
		return RoleNone, fmt.Errorf("auth: AnonymousAccess cannot be \"admin\"; give an account Role = \"admin\" instead")
	default:
		return RoleNone, fmt.Errorf("auth: invalid AnonymousAccess %q (want \"none\", \"read\" or \"write\")", s)
	}
}

// User is a resolved account: its plaintext password and granted role.
type User struct {
	Password string
	Role     Role
}

// UserConfig is one account as it appears in a server config file, where the
// role is still the raw string the operator wrote.
type UserConfig struct {
	Username string
	Password string
	Role     string
}

// BuildStore is how a server turns its [[Users]] config into a Store: it parses
// the anonymous-access string (empty takes def, the server's own default), then
// validates every account. Both checks used to be missing (§5.1 L18) — a
// duplicate username was folded into a map so the last entry silently won, and
// an account with an empty password could be authenticated by anyone who knew
// the name — and each server had its own loop, so a fix had to be made three
// times. A server refuses to start on a broken access list.
func BuildStore(users []UserConfig, anon string, def Role) (*Store, error) {
	anonRole, err := ParseAnonAccess(anon, def)
	if err != nil {
		return nil, err
	}
	byName := make(map[string]User, len(users))
	for _, u := range users {
		if u.Username == "" {
			return nil, fmt.Errorf("auth: a user with an empty Username")
		}
		if strings.TrimSpace(u.Password) == "" {
			return nil, fmt.Errorf("auth: user %q has an empty Password", u.Username)
		}
		if _, dup := byName[u.Username]; dup {
			return nil, fmt.Errorf("auth: duplicate user %q", u.Username)
		}
		role, err := ParseUserRole(u.Role)
		if err != nil {
			return nil, err
		}
		byName[u.Username] = User{Password: u.Password, Role: role}
	}
	return NewStore(byName, anonRole), nil
}

// Store resolves a request's role from HTTP Basic Auth credentials.
type Store struct {
	users map[string]User
	anon  Role
}

// NewStore builds a Store from a username->User map and the anonymous role
// granted to unauthenticated or invalid requests.
func NewStore(users map[string]User, anon Role) *Store {
	return &Store{users: users, anon: anon}
}

// resolve returns the role a request is granted and whether it authenticated as
// a known user. Valid credentials yield max(user role, anonymous role) — the
// anonymous role is a floor available to everyone, so a logged-in user is never
// worse off than an anonymous one. Anything else (no credentials, unknown user,
// wrong password) yields the anonymous role and authed=false. The password
// comparison is constant-time and runs even for unknown users, so response
// timing does not reveal which usernames exist.
func (s *Store) resolve(r *http.Request) (role Role, authed bool) {
	username, password, hasAuth := r.BasicAuth()
	if !hasAuth {
		return s.anon, false
	}
	u, ok := s.users[username] // zero User (empty password) for unknown usernames
	// Compare either way so timing does not depend on username existence.
	match := subtle.ConstantTimeCompare([]byte(password), []byte(u.Password)) == 1
	// A blank configured password is never a match: it would turn "knows the
	// username" into "is authenticated". BuildStore rejects such accounts at
	// load; this is the belt.
	if u.Password == "" {
		match = false
	}
	if ok && match {
		if u.Role > s.anon {
			return u.Role, true
		}
		return s.anon, true
	}
	return s.anon, false
}

// RequireAuthenticated wraps h so that only a request carrying credentials
// for a configured account runs it. Require cannot say this: a store that
// grants the anonymous role read, so that anyone may fetch blobs, answers h
// to anyone too. An instance with no accounts that does grant an anonymous
// role is open by configuration — nothing can authenticate there, so the
// gate would only lock out the operator, and it passes through.
func (s *Store) RequireAuthenticated(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if len(s.users) == 0 && s.anon != RoleNone {
			h(w, r)
			return
		}
		if _, authed := s.resolve(r); !authed {
			w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		h(w, r)
	}
}

// Resolve returns the role a request is authorized as (see resolve).
func (s *Store) Resolve(r *http.Request) Role {
	role, _ := s.resolve(r)
	return role
}

// Authorize reports whether a request may perform access a. When it may not,
// status is the HTTP status to return: 401 when authentication is missing or
// failed (no credentials, unknown user, wrong password), or 403 when a valid
// user authenticated but its role is too low.
func (s *Store) Authorize(r *http.Request, a Access) (ok bool, status int) {
	role, authed := s.resolve(r)
	if role.Allows(a) {
		return true, 0
	}
	if authed {
		return false, http.StatusForbidden
	}
	return false, http.StatusUnauthorized
}

// Require wraps h so it runs only when the request satisfies the access level.
// A 401 rejection carries a Basic-Auth challenge.
func (s *Store) Require(a Access, h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ok, status := s.Authorize(r, a)
		if ok {
			h(w, r)
			return
		}
		if status == http.StatusUnauthorized {
			w.Header().Set("WWW-Authenticate", `Basic realm="Restricted"`)
		}
		http.Error(w, http.StatusText(status), status)
	}
}
