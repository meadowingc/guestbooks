package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"guestbook/constants"

	"golang.org/x/crypto/bcrypt"
	"gorm.io/gorm"
)

func solveTestPow(t *testing.T, scopeID uint) (string, string) {
	t.Helper()
	challenge, err := powChallengeStore.GenerateChallenge(scopeID)
	if err != nil {
		t.Fatal(err)
	}
	for nonce := 0; ; nonce++ {
		candidate := strconv.FormatInt(int64(nonce), 16)
		sum := sha256.Sum256([]byte(challenge + candidate))
		if hasLeadingZeroBits(sum[:], constants.POW_DIFFICULTY) {
			return challenge, candidate
		}
	}
}

func signupFormWithPow(t *testing.T, username, password string) url.Values {
	t.Helper()
	challenge, nonce := solveTestPow(t, signupPowScopeID)
	return url.Values{
		"username":     {username},
		"password":     {password},
		"powChallenge": {challenge},
		"powNonce":     {nonce},
	}
}

func passwordFixture(t *testing.T) (AdminUser, Guestbook) {
	t.Helper()
	user, book := featureFixture(t)
	hash, err := bcrypt.GenerateFromPassword([]byte("original-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&user).Update("password_hash", string(hash)).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.First(&user, user.ID).Error; err != nil {
		t.Fatal(err)
	}
	return user, book
}

func sessionFrom(response *httptest.ResponseRecorder) string {
	for _, cookie := range response.Result().Cookies() {
		if cookie.Name == string(AdminTokenCookieName) && cookie.MaxAge >= 0 {
			return cookie.Value
		}
	}
	return ""
}

func TestAccountSessionLifecycle(t *testing.T) {
	for _, action := range []string{"logout", "change", "reset", "expired", "legacy"} {
		t.Run(action, func(t *testing.T) {
			user, _ := passwordFixture(t)
			router := initRouter()
			old := user
			switch action {
			case "logout":
				requireStatus(t, featureRequest(router, "POST", "/admin/logout", nil, &user, false), 303)
			case "change":
				response := featureRequest(router, "POST", "/admin/change-password", url.Values{
					"current-password": {"original-password"},
					"new-password":     {"replacement"}, "confirm-password": {"replacement"},
				}, &user, false)
				requireStatus(t, response, 303)
				user.SessionToken = sessionFrom(response)
				if user.SessionToken == "" || user.SessionToken == old.SessionToken {
					t.Fatal("password change did not rotate the cookie")
				}
				requireStatus(t, featureRequest(router, "GET", "/admin/settings", nil, &user, true), 200)
			case "reset":
				token := fmt.Sprintf("reset-%d", user.ID)
				if err := db.Model(&user).Updates(map[string]any{"password_reset_token": token, "password_reset_expiry": time.Now().Add(time.Hour).Unix()}).Error; err != nil {
					t.Fatal(err)
				}
				form := url.Values{"token": {token}, "new-password": {"replacement"}, "confirm-password": {"replacement"}}
				requireStatus(t, featureRequest(router, "POST", "/reset-password", form, nil, false), 303)
				requireStatus(t, featureRequest(router, "POST", "/reset-password", form, nil, false), 400)
			case "expired", "legacy":
				expiry := int64(0)
				if action == "expired" {
					expiry = time.Now().Add(-time.Second).Unix()
				}
				if err := db.Model(&user).Update("session_expires_at", expiry).Error; err != nil {
					t.Fatal(err)
				}
			}
			requireStatus(t, featureRequest(router, "GET", "/admin/settings", nil, &old, true), 401)
		})
	}
}

func TestAccountRecoveryInvalidation(t *testing.T) {
	for _, change := range []string{"email", "password"} {
		t.Run(change, func(t *testing.T) {
			user, _ := passwordFixture(t)
			token := fmt.Sprintf("old-link-%d", user.ID)
			if err := db.Model(&user).Updates(map[string]any{"password_reset_token": token, "password_reset_expiry": time.Now().Add(time.Hour).Unix()}).Error; err != nil {
				t.Fatal(err)
			}
			router := initRouter()
			var response *httptest.ResponseRecorder
			if change == "email" {
				response = featureRequest(router, "POST", "/admin/settings",
					url.Values{"settings_section": {"email"}, "email": {"new@example.test"}}, &user, false)
			} else {
				response = featureRequest(router, "POST", "/admin/change-password", url.Values{
					"current-password": {"original-password"}, "new-password": {"replacement"}, "confirm-password": {"replacement"},
				}, &user, false)
			}
			requireStatus(t, response, 303)
			requireStatus(t, featureRequest(router, "POST", "/reset-password",
				url.Values{"token": {token}, "new-password": {"stale-link"}, "confirm-password": {"stale-link"}}, nil, false), 400)
		})
	}
}

func TestAccountStaleSignInCannotUndoReset(t *testing.T) {
	user, _ := passwordFixture(t)
	callback := "regression:stale-sign-in"
	var once sync.Once
	newHash, err := bcrypt.GenerateFromPassword([]byte("newer-password"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if selected, ok := tx.Statement.Dest.(*AdminUser); ok && selected.ID == user.ID {
			once.Do(func() {
				if err := db.Model(&AdminUser{}).Where("id = ?", user.ID).Updates(map[string]any{
					"password_hash": string(newHash), "password_reset_token": "", "password_reset_expiry": 0,
				}).Error; err != nil {
					tx.AddError(err)
				}
			})
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(callback) })
	request := httptest.NewRequest("POST", "/admin/signin",
		strings.NewReader(url.Values{"username": {user.Username}, "password": {"original-password"}}.Encode()))
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	response := httptest.NewRecorder()
	AdminSignIn(response, request)
	requireStatus(t, response, 409)
	if sessionFrom(response) != "" {
		t.Fatal("stale sign-in issued a session")
	}
	var saved AdminUser
	if err := db.First(&saved, user.ID).Error; err != nil {
		t.Fatal(err)
	}
	if bcrypt.CompareHashAndPassword(saved.PasswordHash, []byte("newer-password")) != nil {
		t.Fatal("stale sign-in reverted the password")
	}
}

func TestAccountSignInStorageFailure(t *testing.T) {
	user, _ := passwordFixture(t)
	callback := "regression:session-write"
	if err := db.Callback().Update().Before("gorm:update").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "admin_users" {
			tx.AddError(errors.New("injected session failure"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Update().Remove(callback) })
	response := featureRequest(initRouter(), "POST", "/admin/signin",
		url.Values{"username": {user.Username}, "password": {"original-password"}}, nil, false)
	requireStatus(t, response, 500)
	if sessionFrom(response) != "" {
		t.Fatal("failed session write issued a cookie")
	}
}

func TestAccountLegacyUsernameAndBlankLogin(t *testing.T) {
	user, _ := passwordFixture(t)
	name := " \tlegacy-" + fmt.Sprint(user.ID) + " \t"
	if err := db.Model(&user).Update("username", name).Error; err != nil {
		t.Fatal(err)
	}
	for _, value := range []string{name, strings.TrimSpace(name)} {
		found, err := lookupUsername(value)
		if err != nil || found.ID != user.ID {
			t.Fatalf("legacy lookup %q: user=%d err=%v", value, found.ID, err)
		}
	}
	if _, err := lookupUsername(""); !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatal("blank username must not select an account")
	}
	for _, value := range []string{"", " padded ", strings.TrimSpace(name)} {
		status := 400
		if value == strings.TrimSpace(name) {
			status = 409
		}
		requireStatus(t, featureRequest(initRouter(), "POST", "/admin/signup",
			signupFormWithPow(t, value, "valid-password"), nil, false), status)
	}
}

func TestSignupRequiresValidSingleUsePoWAndRespectsAllowSignups(t *testing.T) {
	router := initRouter()
	_, book := featureFixture(t)

	// 1. Challenge endpoint issues a fresh signup PoW challenge with no-store caching.
	challengeResp := featureRequest(router, "GET", "/api/signup-pow-challenge", nil, nil, false)
	requireStatus(t, challengeResp, http.StatusOK)
	if cc := challengeResp.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", cc)
	}
	var payload struct {
		Challenge  string `json:"challenge"`
		Difficulty int    `json:"difficulty"`
	}
	if err := json.NewDecoder(challengeResp.Body).Decode(&payload); err != nil {
		t.Fatal(err)
	}
	if payload.Challenge == "" || payload.Difficulty != constants.POW_DIFFICULTY {
		t.Fatalf("unexpected signup PoW challenge payload: %+v", payload)
	}

	// 2. Missing PoW, invalid nonce, and cross-scope guestbook PoW are all rejected with 400.
	baseName := fmt.Sprintf("pow_signup_%d", time.Now().UnixNano())
	requireStatus(t, featureRequest(router, "POST", "/admin/signup",
		url.Values{"username": {baseName}, "password": {"valid-password"}}, nil, false), http.StatusBadRequest)
	requireStatus(t, featureRequest(router, "POST", "/admin/signup",
		url.Values{"username": {baseName}, "password": {"valid-password"}, "powChallenge": {payload.Challenge}, "powNonce": {"deadbeef"}}, nil, false), http.StatusBadRequest)

	gbChallenge, gbNonce := solveTestPow(t, book.ID)
	requireStatus(t, featureRequest(router, "POST", "/admin/signup",
		url.Values{"username": {baseName}, "password": {"valid-password"}, "powChallenge": {gbChallenge}, "powNonce": {gbNonce}}, nil, false), http.StatusBadRequest)

	// 3. Valid signup PoW succeeds once and cannot be replayed.
	validForm := signupFormWithPow(t, baseName, "valid-password")
	requireStatus(t, featureRequest(router, "POST", "/admin/signup", validForm, nil, false), http.StatusSeeOther)
	validForm.Set("username", baseName+"_replay")
	requireStatus(t, featureRequest(router, "POST", "/admin/signup", validForm, nil, false), http.StatusBadRequest)

	// 4. When AllowSignups is false, /api/signup-pow-challenge returns 404.
	prevAllow := appConfig.AllowSignups
	appConfig.AllowSignups = false
	t.Cleanup(func() { appConfig.AllowSignups = prevAllow })
	requireStatus(t, featureRequest(initRouter(), "GET", "/api/signup-pow-challenge", nil, nil, false), http.StatusNotFound)
}

func TestPublicGuestbookNoindexHeadersAndMetaTag(t *testing.T) {
	router := initRouter()
	_, book := featureFixture(t)

	pageResp := featureRequest(router, "GET", fmt.Sprintf("/guestbook/%d", book.ID), nil, nil, false)
	requireStatus(t, pageResp, http.StatusOK)
	if got := pageResp.Header().Get("X-Robots-Tag"); got != "noindex, nofollow" {
		t.Fatalf("GET /guestbook/%d X-Robots-Tag = %q, want noindex, nofollow", book.ID, got)
	}
	if !strings.Contains(pageResp.Body.String(), `<meta name="robots" content="noindex, nofollow">`) {
		t.Fatal("guestbook page missing <meta name=\"robots\" content=\"noindex, nofollow\">")
	}

	for _, apiPath := range []string{
		fmt.Sprintf("/api/v1/get-guestbook-messages/%d", book.ID),
		fmt.Sprintf("/api/v2/get-guestbook-messages/%d", book.ID),
	} {
		apiResp := featureRequest(router, "GET", apiPath, nil, nil, false)
		requireStatus(t, apiResp, http.StatusOK)
		if got := apiResp.Header().Get("X-Robots-Tag"); got != "noindex, nofollow" {
			t.Fatalf("GET %s X-Robots-Tag = %q, want noindex, nofollow", apiPath, got)
		}
	}

	landingResp := featureRequest(router, "GET", "/", nil, nil, false)
	requireStatus(t, landingResp, http.StatusOK)
	if got := landingResp.Header().Get("X-Robots-Tag"); strings.Contains(got, "noindex") {
		t.Fatalf("landing page should remain indexable, got X-Robots-Tag=%q", got)
	}
}

func TestAccountVerificationConditionalUpdate(t *testing.T) {
	user, _ := passwordFixture(t)
	token := fmt.Sprintf("verification-%d", user.ID)
	if err := db.Model(&user).Updates(map[string]any{
		"email": "old@example.test", "email_verification_token": token, "email_verified": false,
	}).Error; err != nil {
		t.Fatal(err)
	}
	callback := "regression:verification-change"
	var once sync.Once
	if err := db.Callback().Update().Before("gorm:begin_transaction").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table != "admin_users" {
			return
		}
		updates, ok := tx.Statement.Dest.(map[string]any)
		if !ok || updates["email_verified"] != true {
			return
		}
		once.Do(func() {
			if err := db.Exec("UPDATE admin_users SET email=?, email_verification_token=?, email_notifications=? WHERE id=?",
				"new@example.test", "new-"+token, false, user.ID).Error; err != nil {
				tx.AddError(err)
			}
		})
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Update().Remove(callback) })
	response := httptest.NewRecorder()
	VerifyEmailHandler(response, httptest.NewRequest("GET", "/verify-email?token="+token, nil))
	requireStatus(t, response, 400)
	var saved AdminUser
	if err := db.First(&saved, user.ID).Error; err != nil {
		t.Fatal(err)
	}
	if saved.Email != "new@example.test" || saved.EmailVerified || saved.EmailVerificationToken != "new-"+token {
		t.Fatal("verification overwrote newer settings")
	}
}

func TestAccountResetTokenOneWinner(t *testing.T) {
	user, _ := passwordFixture(t)
	token := fmt.Sprintf("racing-reset-%d", user.ID)
	if err := db.Model(&user).Updates(map[string]any{
		"password_reset_token": token, "password_reset_expiry": time.Now().Add(time.Hour).Unix(),
	}).Error; err != nil {
		t.Fatal(err)
	}
	callback := "regression:reset-race"
	arrived := make(chan struct{}, 2)
	release := make(chan struct{})
	if err := db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if selected, ok := tx.Statement.Dest.(*AdminUser); ok && selected.ID == user.ID && selected.PasswordResetToken == token {
			arrived <- struct{}{}
			<-release
		}
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Callback().Query().Remove(callback) })
	results := make(chan int, 2)
	for i := 0; i < 2; i++ {
		go func() {
			form := url.Values{"token": {token}, "new-password": {"replacement"}, "confirm-password": {"replacement"}}
			request := httptest.NewRequest("POST", "/reset-password", strings.NewReader(form.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response := httptest.NewRecorder()
			ResetPasswordHandler(response, request)
			results <- response.Code
		}()
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for i := 0; i < 2; i++ {
		select {
		case <-arrived:
		case <-ctx.Done():
			close(release)
			t.Fatal("reset handlers did not reach read barrier")
		}
	}
	close(release)
	first, second := <-results, <-results
	if !((first == 303 && second == 400) || (first == 400 && second == 303)) {
		t.Fatalf("reset outcomes = %d/%d; want exactly one success and one consumed-token error", first, second)
	}
}

func TestForgotPasswordCaseInsensitiveEmailIncludesUsernameAndShowsOnResetForm(t *testing.T) {
	acsTestConfig(t)
	queue := isolateApplicationMail(t)
	previousURL := appConfig.PublicURL
	appConfig.PublicURL = "https://guestbooks.example.test"
	t.Cleanup(func() { appConfig.PublicURL = previousURL })

	var mu sync.Mutex
	var sentBodies []string
	mailTestHTTPClient(t, func(request *http.Request) (*http.Response, error) {
		var payload struct {
			Content struct{ PlainText string }
		}
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		mu.Lock()
		sentBodies = append(sentBodies, payload.Content.PlainText)
		mu.Unlock()
		return &http.Response{StatusCode: 202, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})

	sharedEmail := fmt.Sprintf("recover_%d@example.test", time.Now().UnixNano())
	user1, _ := passwordFixture(t)
	user2, _ := passwordFixture(t)
	unverified, _ := passwordFixture(t)

	if err := db.Model(&user1).Updates(map[string]any{"email": sharedEmail, "email_verified": true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&user2).Updates(map[string]any{"email": strings.ToUpper(sharedEmail), "email_verified": true}).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&unverified).Updates(map[string]any{"email": sharedEmail, "email_verified": false}).Error; err != nil {
		t.Fatal(err)
	}

	router := initRouter()
	getResp := featureRequest(router, "GET", "/forgot-password", nil, nil, false)
	requireStatus(t, getResp, http.StatusOK)
	if !strings.Contains(getResp.Body.String(), "Username or Verified Email") {
		t.Fatal("expected /forgot-password form to advertise verified email recovery")
	}

	mixedCaseInput := "  " + strings.ToUpper(sharedEmail[:6]) + sharedEmail[6:] + "  "
	postResp := featureRequest(router, "POST", "/forgot-password", url.Values{"username": {mixedCaseInput}}, nil, false)
	requireStatus(t, postResp, http.StatusOK)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := queue.shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	bodies := append([]string(nil), sentBodies...)
	mu.Unlock()
	if len(bodies) != 2 {
		t.Fatalf("expected 2 recovery emails for the 2 verified accounts (excluding unverified), got %d", len(bodies))
	}
	combined := strings.Join(bodies, "\n---\n")
	if !strings.Contains(combined, "Account username: "+user1.Username) ||
		!strings.Contains(combined, "Account username: "+user2.Username) ||
		strings.Contains(combined, unverified.Username) {
		t.Fatalf("unexpected usernames in recovery emails:\n%s", combined)
	}

	var refreshed AdminUser
	if err := db.First(&refreshed, user1.ID).Error; err != nil {
		t.Fatal(err)
	}
	resetFormResp := featureRequest(router, "GET", "/reset-password?token="+url.QueryEscape(refreshed.PasswordResetToken), nil, nil, false)
	requireStatus(t, resetFormResp, http.StatusOK)
	if !strings.Contains(resetFormResp.Body.String(), "<strong>"+user1.Username+"</strong>") {
		t.Fatal("expected /reset-password page to display the account username")
	}
}
