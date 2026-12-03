package auth_test

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"

	"golang.org/x/crypto/bcrypt"

	"remote-cache/internal/auth"
)

func mustHash(t *testing.T, pw string) []byte {
	t.Helper()
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

func newAuthenticator(t *testing.T) *auth.Authenticator {
	t.Helper()
	return auth.New(auth.NewStaticUsers(map[string]*auth.User{
		"alice": {Username: "alice", PasswordHash: mustHash(t, "s1"), Role: auth.RoleDeveloper},
		"bob":   {Username: "bob", PasswordHash: mustHash(t, "s2"), Role: auth.RoleCIMain},
	}))
}

func TestRequireAuthOutcomes(t *testing.T) {
	a := newAuthenticator(t)
	handler := a.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u, ok := auth.UserFromContext(r.Context())
		if !ok {
			t.Fatal("expected user in context")
		}
		w.Header().Set("X-Username", u.Username)
		w.WriteHeader(http.StatusOK)
	}))

	for _, tc := range []struct {
		name   string
		header string
		want   int
	}{
		{"missing", "", 401},
		{"wrong scheme", "Digest abc", 401},
		{"basic not base64", "Basic !!!", 401},
		{"basic no colon", "Basic " + b64("alice"), 401},
		{"basic unknown user", "Basic " + b64("ghost:s1"), 401},
		{"basic wrong secret", "Basic " + b64("alice:WRONG"), 401},
		{"basic ok", "Basic " + b64("alice:s1"), 200},
		{"basic scheme case-insensitive", "basic " + b64("alice:s1"), 200},
		{"bearer scheme case-insensitive", "bearer alice:s1", 200},
		{"no colon", "Bearer alice", 401},
		{"empty secret", "Bearer alice:", 401},
		{"empty user", "Bearer :s1", 401},
		{"unknown user", "Bearer ghost:s1", 401},
		{"wrong secret", "Bearer alice:WRONG", 401},
		{"ok", "Bearer alice:s1", 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/x", nil)
			req = req.WithContext(auth.WithReqState(req.Context()))
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != tc.want {
				t.Fatalf("status: got %d, want %d", w.Code, tc.want)
			}
			if tc.want == 200 && w.Header().Get("X-Username") != "alice" {
				t.Fatalf("user lost in context: %q", w.Header().Get("X-Username"))
			}
		})
	}
}

func TestRoleCapabilities(t *testing.T) {
	cases := []struct {
		role  auth.Role
		write bool
		wl    auth.Level
		rl    []auth.Level
	}{
		{auth.RoleCIMain, true, auth.LevelMain, []auth.Level{auth.LevelMain}},
		{auth.RoleCIMainRead, false, "", []auth.Level{auth.LevelMain}},
		{auth.RoleCIPR, true, auth.LevelPR, []auth.Level{auth.LevelMain, auth.LevelPR}},
		{auth.RoleDeveloper, false, "", []auth.Level{auth.LevelMain}},
		{auth.RoleDeveloperPR, false, "", []auth.Level{auth.LevelMain, auth.LevelPR}},
	}
	for _, c := range cases {
		if got := c.role.CanWrite(); got != c.write {
			t.Errorf("%s CanWrite: %v, want %v", c.role, got, c.write)
		}
		if got := c.role.WriteLevel(); got != c.wl {
			t.Errorf("%s WriteLevel: %v, want %v", c.role, got, c.wl)
		}
		got := c.role.ReadLevels()
		if len(got) != len(c.rl) {
			t.Errorf("%s ReadLevels len: %d, want %d", c.role, len(got), len(c.rl))
			continue
		}
		for i := range got {
			if got[i] != c.rl[i] {
				t.Errorf("%s ReadLevels[%d]: %v, want %v", c.role, i, got[i], c.rl[i])
			}
		}
	}
}

func TestRoleValid(t *testing.T) {
	if !auth.RoleCIMain.Valid() || !auth.RoleCIMainRead.Valid() || !auth.RoleCIPR.Valid() || !auth.RoleDeveloper.Valid() || !auth.RoleDeveloperPR.Valid() {
		t.Fatal("known roles should be valid")
	}
	if auth.Role("nobody").Valid() {
		t.Fatal("unknown role should not be valid")
	}
}
