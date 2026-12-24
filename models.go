package main

import (
	"net/url"
	"strings"
	"time"

	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// NotificationWindow exists only while a guestbook is cooling down. A zero
// FirstPendingID means the last notification has no follow-up yet.
type NotificationWindow struct {
	GuestbookID    uint      `gorm:"primaryKey;autoIncrement:false"`
	Guestbook      Guestbook `gorm:"constraint:OnDelete:CASCADE;"`
	DueAt          int64     `gorm:"index"`
	FirstPendingID uint
}

type SpamStatus string

const (
	SpamStatusNone      SpamStatus = ""
	SpamStatusSuspected SpamStatus = "suspected"
	SpamStatusSpam      SpamStatus = "spam"
	SpamStatusHam       SpamStatus = "ham"
)

// Guestbook represents a collection of messages for a specific website
type Guestbook struct {
	gorm.Model
	WebsiteURL         string
	Title              string     `gorm:"default:''" json:"-"`
	AdminUserID        uint       `gorm:"index"`
	RequiresApproval   bool       `gorm:"default:false"`
	PowEnabled         bool       `gorm:"default:false"`
	SpamFilterDisabled bool       `gorm:"default:false" json:"-"`
	DateFormat         DateFormat `gorm:"default:''" json:"-"`
	DateFormatPattern  string     `json:"-"`

	SubmissionAction      SubmissionAction `gorm:"default:''" json:"-"`
	SubmissionMessage     string           `json:"-"`
	SubmissionRedirectURL string           `json:"-"`
	CollectEmail          bool             `gorm:"default:false" json:"-"`
	EmailFieldLabel       string           `json:"-"`
	EmailFieldHelp        string           `json:"-"`

	ChallengeQuestion      string
	ChallengeAnswer        string
	ChallengeHint          string
	ChallengeFailedMessage string

	CustomPageCSS string `gorm:"type:text"`

	Messages []Message
}

func (g Guestbook) SpamFilterEnabled() bool {
	return !g.SpamFilterDisabled
}

func (g Guestbook) SuspectedSpamCount() int {
	count := 0
	for _, m := range g.Messages {
		if m.IsSuspectedSpam() {
			count++
		}
	}
	return count
}

// Message represents a guestbook message
type Message struct {
	gorm.Model
	Name            string
	Text            string
	Website         *string
	Email           *string `json:"-"`
	Approved        bool
	SpamStatus      SpamStatus `gorm:"default:'';index" json:"-"`
	SpamScore       float64    `gorm:"default:0" json:"-"`
	GuestbookID     uint       `gorm:"index"`
	Guestbook       Guestbook  `gorm:"constraint:OnUpdate:CASCADE,OnDelete:CASCADE;"`
	ParentMessageID *uint      `gorm:"index"`
	Replies         []Message  `gorm:"foreignKey:ParentMessageID"`
}

func (m Message) IsSuspectedSpam() bool {
	return m.SpamStatus == SpamStatusSuspected && !m.Approved
}

func (m Message) EmailLink() string {
	if m.Email == nil {
		return ""
	}
	return "mailto:" + strings.ReplaceAll(url.QueryEscape(*m.Email), "+", "%20")
}

// AdminUser represents an admin user with access to the admin panel
type AdminUser struct {
	gorm.Model
	Username               string         `gorm:"uniqueIndex"`
	DisplayName            string         `gorm:""`
	PasswordHash           datatypes.JSON `gorm:"type:json"`
	SessionToken           string         `gorm:"index;unique"`
	SessionExpiresAt       int64          `gorm:"default:0"`
	Email                  string         `gorm:""`
	EmailVerified          bool           `gorm:"default:false"`
	EmailVerificationToken string         `gorm:"index"`
	PasswordResetToken     string         `gorm:"index"`
	PasswordResetExpiry    int64          `gorm:""`
	EmailNotifications     bool           `gorm:""`
	EmailNotifySpam        bool           `gorm:"default:false"`
	VerificationAttemptAt  int64          `gorm:"default:0"`
	Guestbooks             []Guestbook    `gorm:"foreignKey:AdminUserID"`
}

// ReplyName returns the display name if set, otherwise the username.
func (u *AdminUser) ReplyName() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

const spamBaselineOwnerID uint = 0

// SpamModelStat stores document counts for the global baseline (AdminUserID = 0)
// and each guestbook owner's isolated spam model (AdminUserID > 0).
type SpamModelStat struct {
	AdminUserID uint  `gorm:"primaryKey;autoIncrement:false"`
	SpamDocs    int64 `gorm:"default:0"`
	HamDocs     int64 `gorm:"default:0"`
}

// SpamToken stores token counts scoped to either the global baseline (AdminUserID = 0)
// or a single guestbook owner's model (AdminUserID > 0).
type SpamToken struct {
	AdminUserID uint   `gorm:"primaryKey;autoIncrement:false"`
	Token       string `gorm:"primaryKey;size:128"`
	SpamCount   int64  `gorm:"default:0"`
	HamCount    int64  `gorm:"default:0"`
}

// SpamTrainingVote records the exact tokens applied for a message or deterministic seed key
// so verdict changes and edits unlearn cleanly without storing raw message text or visitor PII.
type SpamTrainingVote struct {
	ID          uint       `gorm:"primaryKey"`
	VoteKey     string     `gorm:"uniqueIndex;size:128"`
	MessageID   uint       `gorm:"index"`
	AdminUserID uint       `gorm:"index"`
	Label       SpamStatus `gorm:"size:16"`
	TokensJSON  string     `gorm:"type:text"`
	CreatedAt   time.Time  `gorm:"index"`
}

func autoMigrateModels(database *gorm.DB) error {
	if err := database.AutoMigrate(
		&Guestbook{},
		&Message{},
		&AdminUser{},
		&SpamModelStat{},
		&SpamToken{},
		&SpamTrainingVote{},
		&NotificationWindow{},
	); err != nil {
		return err
	}
	if err := database.Exec("CREATE INDEX IF NOT EXISTS idx_messages_created_at ON messages(created_at)").Error; err != nil {
		return err
	}
	return database.Exec(`CREATE INDEX IF NOT EXISTS idx_flagged_links_created_at ON messages(created_at)
		WHERE parent_message_id IS NULL AND website IS NOT NULL AND spam_status IN ('spam','suspected')`).Error
}
