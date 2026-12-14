package server

import (
	"strings"
	"testing"
)

func TestMySQLChangePasswordProperties(t *testing.T) {
	a := newTestApp(t, true)
	owner := a.signup(t, "owner@example.org")
	u := a.signup(t, "member@example.org")
	dev := a.enroll(t, u.AccessToken)
	const path = "/auth/change-password"
	a.json("POST", path, "", nil).expect(t, 401, nil)
	a.json("POST", path, dev.token, nil).expect(t, 401, nil)
	a.json("GET", "/connector/health", u.AccessToken, nil).expect(t, 401, nil)
	old := "long-test-password"
	for _, next := range []string{randomToken("", 12), "新密码 " + randomToken("", 24), randomToken("", 48)} {
		var other authResponse
		before := map[string]string{"email": u.Email, "password": old}
		a.json("POST", "/auth/login", "", before).expect(t, 200, &other)
		salt := randomToken("", 16)
		verifier := passwordVerifier(next, salt)
		for _, bad := range []map[string]string{
			{"newPassword": next},
			{"newPasswordVerifier": verifier},
			{"newPasswordVerifier": verifier[:42], "newPasswordSalt": salt},
			{"newPasswordVerifier": verifier, "newPasswordSalt": strings.Repeat("a", 129)},
		} {
			a.json("POST", path, u.AccessToken, bad).expect(t, 422, nil)
		}
		a.json("GET", "/auth/me", other.AccessToken, nil).expect(t, 200, nil)
		payload := map[string]string{"newPasswordVerifier": verifier, "newPasswordSalt": salt, "userId": owner.UserID}
		a.json("POST", path, u.AccessToken, payload).expect(t, 204, nil)
		a.json("GET", "/auth/me", u.AccessToken, nil).expect(t, 200, nil)
		a.json("GET", "/auth/me", other.AccessToken, nil).expect(t, 401, nil)
		a.json("GET", "/auth/me", owner.AccessToken, nil).expect(t, 200, nil)
		a.json("GET", "/connector/health", dev.token, nil).expect(t, 200, nil)
		a.json("POST", "/auth/login", "", before).expect(t, 401, nil)
		a.json("POST", "/auth/login", "", map[string]string{"email": u.Email, "passwordVerifier": verifier}).expect(t, 200, nil)
		old = next
	}
}

func TestMySQLChangePasswordRevokedSessionCannotOverwrite(t *testing.T) {
	a := newTestApp(t, false)
	u := a.signup(t, "admin@example.org")
	var other authResponse
	a.json("POST", "/auth/login", "", map[string]string{"email": u.Email, "password": "long-test-password"}).expect(t, 200, &other)
	results := make(chan testResponse, 2)
	for _, token := range []string{u.AccessToken, other.AccessToken} {
		go func() {
			results <- a.json("POST", "/auth/change-password", token, map[string]string{
				"newPasswordVerifier": randomToken("", 32), "newPasswordSalt": randomToken("", 16),
			})
		}()
	}
	first, second := <-results, <-results
	if first.status == 401 {
		first, second = second, first
	}
	first.expect(t, 204, nil)
	second.expect(t, 401, nil)
}
