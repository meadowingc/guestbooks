package main

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

func deleteAccountRequest(user *AdminUser, password string) *httptest.ResponseRecorder {
	return featureRequest(initRouter(), "POST", "/admin/settings/delete-account",
		url.Values{"delete-account-password": {password}}, user, false)
}

func countAccountData(t *testing.T, user AdminUser, guestbookIDs ...uint) (users, books, messages int64) {
	t.Helper()
	if err := db.Unscoped().Model(&AdminUser{}).Where("id = ?", user.ID).Count(&users).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Unscoped().Model(&Guestbook{}).Where("admin_user_id = ?", user.ID).Count(&books).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Unscoped().Model(&Message{}).Where("guestbook_id IN ?", guestbookIDs).Count(&messages).Error; err != nil {
		t.Fatal(err)
	}
	return
}

func TestDeleteAccountPurgesOwnedDataOnly(t *testing.T) {
	user, book := passwordFixture(t)
	deletedBook := Guestbook{WebsiteURL: "https://deleted.example.test", AdminUserID: user.ID}
	if err := db.Create(&deletedBook).Error; err != nil {
		t.Fatal(err)
	}
	root := dataMessage(t, book, nil, true)
	dataMessage(t, book, &root.ID, true)
	dataMessage(t, book, nil, false)
	softDeleted := dataMessage(t, book, nil, true)
	if err := db.Delete(&softDeleted).Error; err != nil {
		t.Fatal(err)
	}
	dataMessage(t, deletedBook, nil, true)
	if err := softDeleteGuestbook(deletedBook.ID); err != nil {
		t.Fatal(err)
	}
	other, otherBook := passwordFixture(t)
	otherMessage := dataMessage(t, otherBook, nil, true)
	messageCache.SetMessages(book.ID, []Message{root})

	response := deleteAccountRequest(&user, "original-password")
	requireStatus(t, response, http.StatusSeeOther)
	if location := response.Header().Get("Location"); location != "/admin/signin?account_deleted=1" {
		t.Fatalf("redirect = %q", location)
	}
	cleared := false
	for _, cookie := range response.Result().Cookies() {
		cleared = cleared || (cookie.Name == string(AdminTokenCookieName) && cookie.MaxAge < 0)
	}
	if !cleared {
		t.Fatal("session cookie was not cleared")
	}
	if users, books, messages := countAccountData(t, user, book.ID, deletedBook.ID); users+books+messages != 0 {
		t.Fatalf("left users=%d guestbooks=%d messages=%d", users, books, messages)
	}
	if _, ok := messageCache.GetMessages(book.ID); ok {
		t.Fatal("deleted guestbook stayed cached")
	}
	if users, books, messages := countAccountData(t, other, otherBook.ID); users != 1 || books != 1 || messages != 1 {
		t.Fatalf("other account changed: users=%d guestbooks=%d messages=%d", users, books, messages)
	}
	if err := db.First(&Message{}, otherMessage.ID).Error; err != nil {
		t.Fatal(err)
	}

	router := initRouter()
	requireStatus(t, featureRequest(router, "GET", "/admin/settings", nil, &user, true), http.StatusUnauthorized)
	id := fmt.Sprint(book.ID)
	for _, path := range []string{
		"/guestbook/" + id,
		"/api/v1/get-guestbook-messages/" + id,
		"/api/v2/get-guestbook-messages/" + id,
		"/resources/js/embed_script/" + id + "/script.js",
	} {
		if got := featureRequest(router, "GET", path, nil, nil, false).Code; got != http.StatusNotFound {
			t.Errorf("%s returned %d after account deletion", path, got)
		}
	}
	signin := featureRequest(router, "GET", "/admin/signin?account_deleted=1", nil, nil, false)
	if !strings.Contains(signin.Body.String(), "permanently deleted") {
		t.Fatal("sign-in page did not confirm the deletion")
	}
	requireStatus(t, featureRequest(router, "POST", "/admin/signin",
		url.Values{"username": {user.Username}, "password": {"original-password"}}, nil, false), http.StatusUnauthorized)
	requireStatus(t, featureRequest(router, "POST", "/admin/signup",
		url.Values{"username": {user.Username}, "password": {"new-password"}}, nil, false), http.StatusSeeOther)
}

func TestDeleteAccountRejectionsKeepData(t *testing.T) {
	for _, test := range []struct {
		name   string
		status int
		send   func(t *testing.T, user *AdminUser, book Guestbook) *httptest.ResponseRecorder
	}{
		{"wrong password", http.StatusUnauthorized, func(_ *testing.T, user *AdminUser, _ Guestbook) *httptest.ResponseRecorder {
			return deleteAccountRequest(user, "wrong-password")
		}},
		{"empty password", http.StatusUnauthorized, func(_ *testing.T, user *AdminUser, _ Guestbook) *httptest.ResponseRecorder {
			return deleteAccountRequest(user, "")
		}},
		{"unauthenticated", http.StatusSeeOther, func(*testing.T, *AdminUser, Guestbook) *httptest.ResponseRecorder {
			return deleteAccountRequest(nil, "original-password")
		}},
		{"missing csrf", http.StatusForbidden, func(_ *testing.T, user *AdminUser, _ Guestbook) *httptest.ResponseRecorder {
			request := httptest.NewRequest("POST", "/admin/settings/delete-account",
				strings.NewReader(url.Values{"delete-account-password": {"original-password"}}.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			request.Header.Set("Origin", PublicURL())
			request.AddCookie(&http.Cookie{Name: string(AdminTokenCookieName), Value: user.SessionToken})
			response := httptest.NewRecorder()
			initRouter().ServeHTTP(response, request)
			return response
		}},
		{"foreign reply", http.StatusConflict, func(t *testing.T, user *AdminUser, book Guestbook) *httptest.ResponseRecorder {
			root := dataMessage(t, book, nil, true)
			_, otherBook := featureFixture(t)
			dataMessage(t, otherBook, &root.ID, true)
			return deleteAccountRequest(user, "original-password")
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			user, book := passwordFixture(t)
			dataMessage(t, book, nil, true)
			response := test.send(t, &user, book)
			requireStatus(t, response, test.status)
			if users, books, messages := countAccountData(t, user, book.ID); users != 1 || books != 1 || messages == 0 {
				t.Fatalf("rejected deletion changed data: users=%d guestbooks=%d messages=%d", users, books, messages)
			}
			requireStatus(t, featureRequest(initRouter(), "GET", "/admin/settings", nil, &user, true), http.StatusOK)
		})
	}
}

func TestCreateGuestbookAfterAccountDeletionLeavesNoOrphan(t *testing.T) {
	user, book := passwordFixture(t)
	stale := user
	if _, err := hardDeleteAccount(&user); err != nil {
		t.Fatal(err)
	}
	late := Guestbook{WebsiteURL: "https://late.example.test"}
	if err := createGuestbookForSession(&stale, &late); !errors.Is(err, ErrAdminSessionInvalid) {
		t.Fatalf("create after deletion error = %v", err)
	}
	if users, books, _ := countAccountData(t, user, book.ID); users != 0 || books != 0 {
		t.Fatalf("users=%d guestbooks=%d remain after deletion", users, books)
	}
}

func TestHardDeleteAccountRequiresCurrentCredentials(t *testing.T) {
	user, book := passwordFixture(t)
	stale := user
	hash, err := bcrypt.GenerateFromPassword([]byte("changed"), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&user).Update("password_hash", string(hash)).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := hardDeleteAccount(&stale); !errors.Is(err, ErrAccountChanged) {
		t.Fatalf("stale credentials error = %v", err)
	}
	if users, books, _ := countAccountData(t, user, book.ID); users != 1 || books != 1 {
		t.Fatal("stale credentials deleted the account")
	}
}
