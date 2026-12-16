package auth

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestRoleAllows(t *testing.T) {
	cases := []struct {
		role   Role
		access Access
		want   bool
	}{
		{RoleNone, AccessRead, false},
		{RoleNone, AccessWrite, false},
		{RoleRead, AccessRead, true},
		{RoleRead, AccessWrite, false},
		{RoleWrite, AccessRead, true},
		{RoleWrite, AccessWrite, true},
		{RoleWrite, AccessAdmin, false},
		{RoleRead, AccessAdmin, false},
		{RoleNone, AccessAdmin, false},
		{RoleAdmin, AccessRead, true},
		{RoleAdmin, AccessWrite, true},
		{RoleAdmin, AccessAdmin, true},
	}
	for _, c := range cases {
		if got := c.role.Allows(c.access); got != c.want {
			t.Errorf("Role(%d).Allows(%d) = %v, want %v", c.role, c.access, got, c.want)
		}
	}
}

func TestParseUserRole(t *testing.T) {
	cases := []struct {
		in      string
		want    Role
		wantErr bool
	}{
		{"", RoleWrite, false},
		{"write", RoleWrite, false},
		{"readwrite", RoleWrite, false},
		{"admin", RoleAdmin, false},
		{" Admin ", RoleAdmin, false},
		{"read", RoleRead, false},
		{"readonly", RoleRead, false},
		{" READ ", RoleRead, false},
		{"none", RoleNone, true},
		{"bogus", RoleNone, true},
	}
	for _, c := range cases {
		got, err := ParseUserRole(c.in)
		if (err != nil) != c.wantErr {
			t.Errorf("ParseUserRole(%q) err = %v, wantErr %v", c.in, err, c.wantErr)
		}
		if !c.wantErr && got != c.want {
			t.Errorf("ParseUserRole(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func TestParseAnonAccess(t *testing.T) {
	cases := []struct {
		in      string
		def     Role
		want    Role
		wantErr bool
	}{
		{"", RoleNone, RoleNone, false},
		{"", RoleWrite, RoleWrite, false},
		{"none", RoleWrite, RoleNone, false},
		{"read", RoleNone, RoleRead, false},
		{"write", RoleNone, RoleWrite, false},
		{"bogus", RoleWrite, RoleNone, true},
		// Anonymous requests can never manage a server.
		{"admin", RoleWrite, RoleNone, true},
	}
	for _, c := range cases {
		got, err := ParseAnonAccess(c.in, c.def)
		if (err != nil) != c.wantErr {
			t.Errorf("ParseAnonAccess(%q) err = %v, wantErr %v", c.in, err, c.wantErr)
		}
		if !c.wantErr && got != c.want {
			t.Errorf("ParseAnonAccess(%q) = %d, want %d", c.in, got, c.want)
		}
	}
}

func newReq(t *testing.T, user, pass string, withAuth bool) *http.Request {
	t.Helper()
	r, err := http.NewRequest(http.MethodGet, "/", nil)
	if err != nil {
		t.Fatal(err)
	}
	if withAuth {
		r.SetBasicAuth(user, pass)
	}
	return r
}

func TestStoreResolve(t *testing.T) {
	store := NewStore(map[string]User{
		"writer": {Password: "wpass", Role: RoleWrite},
		"reader": {Password: "rpass", Role: RoleRead},
	}, RoleRead)

	cases := []struct {
		name       string
		user, pass string
		withAuth   bool
		want       Role
	}{
		{"valid writer", "writer", "wpass", true, RoleWrite},
		{"valid reader", "reader", "rpass", true, RoleRead},
		{"wrong password falls to anon", "writer", "nope", true, RoleRead},
		{"unknown user falls to anon", "ghost", "x", true, RoleRead},
		{"no credentials falls to anon", "", "", false, RoleRead},
	}
	for _, c := range cases {
		got := store.Resolve(newReq(t, c.user, c.pass, c.withAuth))
		if got != c.want {
			t.Errorf("%s: Resolve = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestStoreAuthorizeStatus(t *testing.T) {
	store := NewStore(map[string]User{
		"writer": {Password: "wpass", Role: RoleWrite},
		"reader": {Password: "rpass", Role: RoleRead},
	}, RoleRead) // anonymous may read

	cases := []struct {
		name       string
		user, pass string
		withAuth   bool
		access     Access
		wantOK     bool
		wantStatus int
	}{
		{"anon read allowed", "", "", false, AccessRead, true, 0},
		{"anon write -> 401", "", "", false, AccessWrite, false, http.StatusUnauthorized},
		{"wrong password write -> 401", "writer", "nope", true, AccessWrite, false, http.StatusUnauthorized},
		{"unknown user write -> 401", "ghost", "x", true, AccessWrite, false, http.StatusUnauthorized},
		{"valid reader write -> 403", "reader", "rpass", true, AccessWrite, false, http.StatusForbidden},
		{"valid writer write -> ok", "writer", "wpass", true, AccessWrite, true, 0},
	}
	for _, c := range cases {
		ok, status := store.Authorize(newReq(t, c.user, c.pass, c.withAuth), c.access)
		if ok != c.wantOK || status != c.wantStatus {
			t.Errorf("%s: Authorize = (%v, %d), want (%v, %d)", c.name, ok, status, c.wantOK, c.wantStatus)
		}
	}
}

// A logged-in user is never worse off than an anonymous one: the anonymous role
// is a floor.
func TestStoreAnonFloor(t *testing.T) {
	store := NewStore(map[string]User{
		"reader": {Password: "rpass", Role: RoleRead},
	}, RoleWrite) // anonymous may write
	if got := store.Resolve(newReq(t, "reader", "rpass", true)); got != RoleWrite {
		t.Errorf("authenticated reader with anon=write: Resolve = %d, want RoleWrite (floor)", got)
	}
}

// RequireAuthenticated is the gate for endpoints that report the server's own
// internals: the anonymous role, however generous, is not enough — but a
// server with no accounts at all stays reachable, or the gate would lock out
// an open local instance entirely.
func TestRequireAuthenticated(t *testing.T) {
	ok := 0
	h := func(w http.ResponseWriter, r *http.Request) {
		ok++
		w.WriteHeader(http.StatusOK)
	}

	open := NewStore(map[string]User{"reader": {Password: "rpass", Role: RoleRead}}, RoleRead)
	rec := httptest.NewRecorder()
	open.RequireAuthenticated(h)(rec, newReq(t, "", "", false))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("anon against an account-backed store = %d, want 401", rec.Code)
	}
	rec = httptest.NewRecorder()
	open.RequireAuthenticated(h)(rec, newReq(t, "reader", "rpass", true))
	if rec.Code != http.StatusOK || ok != 1 {
		t.Errorf("authenticated reader = %d (handler ran %d times), want 200", rec.Code, ok)
	}

	noAccounts := NewStore(nil, RoleWrite)
	rec = httptest.NewRecorder()
	noAccounts.RequireAuthenticated(h)(rec, newReq(t, "", "", false))
	if rec.Code != http.StatusOK || ok != 2 {
		t.Errorf("anon against a store with no accounts = %d (handler ran %d times), want 200", rec.Code, ok)
	}

	// No accounts and no anonymous role is a closed server, not an open one:
	// the endpoint stays shut.
	closed := NewStore(nil, RoleNone)
	rec = httptest.NewRecorder()
	closed.RequireAuthenticated(h)(rec, newReq(t, "", "", false))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("anon against a closed store = %d, want 401", rec.Code)
	}
}

func TestStoreResolveAnonNone(t *testing.T) {
	store := NewStore(map[string]User{"writer": {Password: "wpass", Role: RoleWrite}}, RoleNone)
	if got := store.Resolve(newReq(t, "", "", false)); got != RoleNone {
		t.Errorf("anonymous Resolve = %d, want RoleNone", got)
	}
	if got := store.Resolve(newReq(t, "writer", "wpass", true)); got != RoleWrite {
		t.Errorf("writer Resolve = %d, want RoleWrite", got)
	}
}
