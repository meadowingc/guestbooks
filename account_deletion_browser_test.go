//go:build browser

package main

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

func submitBrowserFormWithDialog(t *testing.T, page *rod.Page, selector string, accept bool) {
	t.Helper()
	wait, handle := page.MustHandleDialog()
	var navigated func()
	if accept {
		navigationPage, cancel := page.WithCancel()
		defer cancel()
		navigated = navigationPage.EachEvent(func(event *proto.PageFrameNavigated) bool {
			return event.Frame.ID == page.FrameID
		})
	}
	clicked := make(chan error, 1)
	go func() {
		clicked <- page.MustElement(selector+" [type='submit']").Click(proto.InputMouseButtonLeft, 1)
	}()
	wait()
	handle(accept, "")
	if err := <-clicked; err != nil {
		t.Fatal(err)
	}
	if accept {
		navigated()
		page.MustWaitLoad()
	}
}

func TestAccountDeletionBrowserJourney(t *testing.T) {
	resetTestRouter()
	page := browser.MustPage(testBaseURL).Timeout(60 * time.Second)
	defer page.MustClose()
	username := fmt.Sprintf("delete_journey_%d", time.Now().UnixNano())
	password := "journey-password"

	page.MustNavigate(testBaseURL + "/admin/signup").MustWaitLoad()
	page.MustElement("input[name='username']").MustInput(username)
	page.MustElement("input[name='password']").MustInput(password)
	page.MustElement("input[type='checkbox']").MustClick()
	submitBrowserForm(page, "form.auth-form")

	page.MustNavigate(testBaseURL + "/admin/guestbook/new").MustWaitLoad()
	page.MustElement("input[name='websiteURL']").MustInput("https://delete-journey.example")
	submitBrowserForm(page, "#guestbook-edit-form")
	var user AdminUser
	if err := db.Where("username = ?", username).First(&user).Error; err != nil {
		t.Fatal(err)
	}
	var book Guestbook
	if err := db.Where("admin_user_id = ?", user.ID).First(&book).Error; err != nil {
		t.Fatal(err)
	}
	publicURL := fmt.Sprintf("%s/guestbook/%d", testBaseURL, book.ID)

	page.MustNavigate(publicURL)
	waitForGuestbook(page)
	page.MustElement("#guestbooks___guestbook-form input[name='name']").MustInput("Visitor")
	page.MustElement("#guestbooks___guestbook-form textarea[name='text']").MustInput("Goodbye soon")
	page.MustElement("#guestbooks___guestbook-form input[type='submit']").MustClick()
	page.MustWait(`() => document.querySelector("#guestbooks___guestbook-messages-container")?.textContent.includes("Goodbye soon")`)

	page.MustNavigate(testBaseURL + "/admin/settings").MustWaitLoad()
	page.MustElement("#accept-cookies").MustClick()
	form := "#delete-account-form"
	page.MustElement(form + " input[name='delete-account-password']").MustInput(password)
	submitBrowserFormWithDialog(t, page, form, false)
	if !strings.HasSuffix(page.MustInfo().URL, "/admin/settings") || db.First(&AdminUser{}, user.ID).Error != nil {
		t.Fatal("dismissing the confirmation still deleted the account")
	}
	// Chrome stalls the next synthetic click after a dismissed dialog; a fresh document avoids it.
	page.MustReload().MustWaitLoad()

	page.MustElement(form + " input[name='delete-account-password']").MustSelectAllText().MustInput("wrong-password")
	submitBrowserFormWithDialog(t, page, form, true)
	if !strings.Contains(page.MustElement("#settings-notice").MustText(), "password is incorrect") {
		t.Fatal("wrong password did not explain the refusal")
	}
	if db.First(&AdminUser{}, user.ID).Error != nil {
		t.Fatal("wrong password deleted the account")
	}

	page.MustElement(form + " input[name='delete-account-password']").MustInput(password)
	submitBrowserFormWithDialog(t, page, form, true)
	if !strings.HasSuffix(page.MustInfo().URL, "/admin/signin?account_deleted=1") ||
		!strings.Contains(page.MustElement("[role='status']").MustText(), "permanently deleted") {
		t.Fatalf("deletion did not land on the confirmation: %s", page.MustInfo().URL)
	}

	page.MustNavigate(testBaseURL + "/admin").MustWaitLoad()
	if !strings.Contains(page.MustInfo().URL, "/admin/signin") {
		t.Fatal("deleted account still reached the dashboard")
	}
	page.MustElement("input[name='username']").MustInput(username)
	page.MustElement("input[name='password']").MustInput(password)
	submitBrowserForm(page, "form.auth-form")
	if !strings.Contains(page.MustElement("body").MustText(), "Invalid username or password") {
		t.Fatal("deleted credentials still signed in")
	}

	response, err := http.Get(publicURL)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("public guestbook returned %d after account deletion", response.StatusCode)
	}
}
