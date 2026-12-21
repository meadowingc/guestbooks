package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"guestbook/constants"

	"gorm.io/gorm"
)

func TestNotificationDigestWindows(t *testing.T) {
	isolatedDataDatabase(t)
	owner, book := featureFixture(t)
	owner.Email, owner.EmailVerified, owner.EmailNotifications = "owner@example.test", true, true
	if err := db.Save(&owner).Error; err != nil {
		t.Fatal(err)
	}
	start := time.Now().Truncate(time.Second)
	private := "visitor@example.test"
	post := func(text string, when time.Time, immediate bool) Message {
		t.Helper()
		m := Message{GuestbookID: book.ID, Text: text, Name: "Visitor", Email: &private}
		if err := writeTransaction(db, func(tx *gorm.DB) error {
			if err := tx.Create(&m).Error; err != nil {
				return err
			}
			got, err := reserveNotification(tx, m, when)
			if got != immediate {
				t.Errorf("%s immediate=%v, want %v", text, got, immediate)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return m
	}
	claim := func(when time.Time, want int64) notificationDigest {
		t.Helper()
		var d notificationDigest
		if err := writeTransaction(db, func(tx *gorm.DB) error {
			var err error
			d, err = claimDigest(tx, book.ID, when)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if d.total != want {
			t.Fatalf("digest total=%d, want %d", d.total, want)
		}
		return d
	}
	first := post("immediate", start, true)
	for i := 1; i <= 5; i++ {
		post(fmt.Sprintf("message #%d", i), start.Add(time.Duration(i)*time.Minute), false)
	}
	deleted := post("deleted", start.Add(10*time.Minute), false)
	if err := db.Delete(&deleted).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Create(&[]Message{
		{GuestbookID: book.ID, ParentMessageID: &first.ID, Text: "owner reply"},
		{GuestbookID: book.ID, SpamStatus: SpamStatusSuspected, Text: "unwanted"},
	}).Error; err != nil {
		t.Fatal(err)
	}
	claim(start.Add(39*time.Minute), 0)
	d := claim(start.Add(40*time.Minute), 5)
	subject, body := d.mail()
	if !strings.Contains(subject, "5 new messages") || len(d.messages) != 3 || d.messages[0].Text != "message #5" {
		t.Fatalf("wrong digest: %s\n%s", subject, body)
	}
	for _, want := range []string{"message #5", "message #4", "message #3", "2 more", "Needs approval:", fmt.Sprintf("%s/admin/guestbook/%d", PublicURL(), book.ID)} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in digest", want)
		}
	}
	for _, unwanted := range []string{private, "message #2", "immediate", "deleted", "owner reply", "unwanted"} {
		if strings.Contains(body, unwanted) {
			t.Errorf("unexpected %q in digest", unwanted)
		}
	}
	claim(start.Add(40*time.Minute), 0)
	post("next window", start.Add(41*time.Minute), false)
	claim(start.Add(80*time.Minute), 1)
	claim(start.Add(120*time.Minute), 0)
	if err := db.First(&NotificationWindow{}, book.ID).Error; err != gorm.ErrRecordNotFound {
		t.Fatalf("idle cooldown not removed: %v", err)
	}
	post("fresh start", start.Add(121*time.Minute), true)
	post("no longer wanted", start.Add(122*time.Minute), false)
	response := featureRequest(initRouter(), "POST", "/admin/settings",
		url.Values{"settings_section": {"email"}, "email": {owner.Email}}, &owner, false)
	requireStatus(t, response, http.StatusSeeOther)
	if err := db.Model(&owner).Update("email_notifications", true).Error; err != nil {
		t.Fatal(err)
	}
	claim(start.Add(165*time.Minute), 0)
}

func TestSubmissionQueuesOneDigestWithoutAnotherPost(t *testing.T) {
	if constants.DEBUG_MODE {
		t.Skip("debug builds skip delivery")
	}
	isolatedDataDatabase(t)
	acsTestConfig(t)
	queue := isolateApplicationMail(t)
	owner, book := featureFixture(t)
	owner.Email, owner.EmailVerified, owner.EmailNotifications = "owner@example.test", true, true
	if err := db.Save(&owner).Error; err != nil {
		t.Fatal(err)
	}
	bodies := make(chan string, 5)
	mailTestHTTPClient(t, func(request *http.Request) (*http.Response, error) {
		var payload struct{ Content struct{ PlainText string } }
		if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
			t.Error(err)
		}
		bodies <- payload.Content.PlainText
		return &http.Response{StatusCode: 202, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})
	router := initRouter()
	for _, text := range []string{"First", "Second", "Third"} {
		response := featureRequest(router, "POST", fmt.Sprintf("/guestbook/%d/submit", book.ID),
			url.Values{"name": {"Reader"}, "text": {text}}, nil, true)
		requireStatus(t, response, http.StatusCreated)
	}
	flushNotificationDigests(t.Context(), time.Now().Add(41*time.Minute))
	flushNotificationDigests(t.Context(), time.Now().Add(42*time.Minute))
	if err := queue.shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(bodies) != 2 {
		t.Fatalf("expected one immediate mail and one digest, got %d", len(bodies))
	}
	close(bodies)
	for body := range bodies {
		if strings.Contains(body, "First") == strings.Contains(body, "Second") ||
			strings.Contains(body, "Second") != strings.Contains(body, "Third") {
			t.Errorf("unexpected notification grouping: %s", body)
		}
	}
}
