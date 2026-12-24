package main

import (
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"unicode/utf8"

	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

//go:embed spam_seed_data.json
var embeddedSpamSeedJSON []byte

type spamSeedSample struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

type spamSeedDataset struct {
	Version     int              `json:"version"`
	Attribution string           `json:"attribution"`
	Spam        []spamSeedSample `json:"spam"`
	Ham         []spamSeedSample `json:"ham"`
}

type preparedSeedVote struct {
	VoteKey string
	Label   SpamStatus
	Name    string
	Text    string
}

type spamSeedReport struct {
	BaselineSpamCandidates int
	BaselineHamCandidates  int
	SourceSpamCandidates   int
	SourceHamCandidates    int
	AppliedNewVotes        int
	SkippedExistingVotes   int
	FinalSpamDocs          int64
	FinalHamDocs           int64
	DistinctTokens         int64

	EvaluatedSpamCount      int
	DetectedSpamCount       int
	EvaluatedVerifiedHam    int
	FalsePositiveHamCount   int
	ActiveUnflaggedMessages int
	ActiveSuspectedInSource int
}

const (
	maxSourceSpamPerGuestbook = 40
	maxSourceHamPerGuestbook  = 15
	maxDuplicateTemplateSeeds = 2
)

func loadEmbeddedSpamSeedDataset() (spamSeedDataset, error) {
	var ds spamSeedDataset
	if err := json.Unmarshal(embeddedSpamSeedJSON, &ds); err != nil {
		return ds, fmt.Errorf("parse embedded spam seed dataset: %w", err)
	}
	return ds, nil
}

func seedSampleKey(prefix string, label SpamStatus, name, text string) string {
	norm := strings.ToLower(strings.TrimSpace(name)) + "\x00" +
		strings.ToLower(strings.TrimSpace(text))
	sum := sha256.Sum256([]byte(string(label) + "\x00" + norm))
	return prefix + ":" + hex.EncodeToString(sum[:12])
}

func buildBaselineSeedVotes(ds spamSeedDataset) []preparedSeedVote {
	votes := make([]preparedSeedVote, 0, len(ds.Spam)+len(ds.Ham))
	for _, s := range ds.Spam {
		votes = append(votes, preparedSeedVote{
			VoteKey: seedSampleKey("seed:baseline", SpamStatusSpam, s.Name, s.Text),
			Label:   SpamStatusSpam,
			Name:    s.Name,
			Text:    s.Text,
		})
	}
	for _, h := range ds.Ham {
		votes = append(votes, preparedSeedVote{
			VoteKey: seedSampleKey("seed:baseline", SpamStatusHam, h.Name, h.Text),
			Label:   SpamStatusHam,
			Name:    h.Name,
			Text:    h.Text,
		})
	}
	return votes
}

// ensureEmbeddedSpamBaseline populates (or tops up) the global baseline model
// (AdminUserID = 0) on startup using deterministic idempotent seed vote keys.
func ensureEmbeddedSpamBaseline(database *gorm.DB) error {
	ds, err := loadEmbeddedSpamSeedDataset()
	if err != nil {
		return err
	}
	var stat SpamModelStat
	lookup := database.Where("admin_user_id = ?", spamBaselineOwnerID).Limit(1).Find(&stat)
	if lookup.Error != nil {
		return lookup.Error
	}
	if lookup.RowsAffected > 0 && stat.SpamDocs >= int64(len(ds.Spam)) && stat.HamDocs >= int64(len(ds.Ham)) {
		return nil
	}
	_, _, err = applyPreparedSeedVotes(database, buildBaselineSeedVotes(ds))
	return err
}

func hostFromURLString(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "//") {
		trimmed = "https:" + trimmed
	} else if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	host := strings.TrimPrefix(strings.ToLower(parsed.Hostname()), "www.")
	return strings.Trim(host, ".")
}

func isLikelyOwnerTestMessage(name, website, text, guestbookWebsiteURL string) bool {
	trimmedText := strings.ToLower(strings.TrimSpace(text))
	trimmedName := strings.ToLower(strings.TrimSpace(name))

	switch trimmedText {
	case "test", "testing", "test!", "testing!", "test 123", "123", "hello", "hello!", "hi", "hi!", "asdf", "first", "first!":
		return true
	}
	if utf8.RuneCountInString(trimmedText) <= 24 && (strings.HasPrefix(trimmedText, "test ") || strings.HasSuffix(trimmedText, " test") || trimmedName == "test" || trimmedName == "admin") {
		return true
	}

	gbHost := hostFromURLString(guestbookWebsiteURL)
	msgHost := hostFromURLString(website)
	if gbHost != "" && msgHost != "" && gbHost == msgHost {
		return true
	}
	return false
}

func hasHighConfidenceDeletedSpamSignal(tokens []string) bool {
	tokenSet := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		tokenSet[tok] = struct{}{}
	}
	for _, strong := range []string{
		"feat:html_link",
		"feat:bbcode_link",
		"feat:mixed_script",
		"feat:url_in_name",
		"feat:urls_in_text_many",
	} {
		if _, ok := tokenSet[strong]; ok {
			return true
		}
	}
	_, hasURLInText := tokenSet["feat:urls_in_text_1"]
	_, hasCurrencyPromo := tokenSet["feat:currency_promo"]
	return hasCurrencyPromo && hasURLInText
}

type sourceMessageRow struct {
	ID                  uint
	GuestbookID         uint
	Name                string
	Website             *string
	Text                string
	Approved            bool
	Deleted             bool
	SpamStatus          string
	RequiresApproval    bool
	GuestbookWebsiteURL string
	HasOwnerReply       bool
	ManuallyApproved    bool
}

func openSQLiteForSeed(path string, readOnly bool) (*gorm.DB, error) {
	dsn := "file:" + path + "?mode=rwc&_journal_mode=WAL&_busy_timeout=5000"
	if readOnly {
		dsn = "file:" + path + "?mode=ro&_busy_timeout=5000"
	}
	return gorm.Open(sqlite.Open(dsn), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
}

func loadSourceMessages(sourceDB *gorm.DB) ([]sourceMessageRow, error) {
	hasSpamStatus := sourceDB.Migrator().HasColumn(&Message{}, "spam_status")
	spamSelect := "'' AS spam_status"
	if hasSpamStatus {
		spamSelect = "COALESCE(m.spam_status, '') AS spam_status"
	}

	query := fmt.Sprintf(`
		SELECT
			m.id AS id,
			m.guestbook_id AS guestbook_id,
			m.name AS name,
			m.website AS website,
			m.text AS text,
			m.approved AS approved,
			(m.deleted_at IS NOT NULL) AS deleted,
			%s,
			g.requires_approval AS requires_approval,
			g.website_url AS guestbook_website_url,
			EXISTS (
				SELECT 1 FROM messages AS r
				WHERE r.parent_message_id = m.id AND r.deleted_at IS NULL
			) AS has_owner_reply,
			(m.approved = 1 AND (strftime('%%s', m.updated_at) - strftime('%%s', m.created_at)) >= 3) AS manually_approved
		FROM messages AS m
		JOIN guestbooks AS g ON g.id = m.guestbook_id AND g.deleted_at IS NULL
		JOIN admin_users AS u ON u.id = g.admin_user_id AND u.deleted_at IS NULL
		WHERE m.parent_message_id IS NULL
		ORDER BY m.id ASC
	`, spamSelect)

	var rows []sourceMessageRow
	if err := sourceDB.Raw(query).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("scan source messages: %w", err)
	}
	return rows, nil
}

func extractCorpusFromSourceRows(rows []sourceMessageRow) (spamSeeds []preparedSeedVote, hamSeeds []preparedSeedVote, verifiedHamRows []sourceMessageRow) {
	spamPerGB := make(map[uint]int)
	hamPerGB := make(map[uint]int)
	templateCounts := make(map[string]int)

	for _, row := range rows {
		website := ""
		if row.Website != nil {
			website = *row.Website
		}
		tokens := tokenizeSpamInput(row.Name, row.Text)
		if len(tokens) == 0 {
			continue
		}

		if row.Deleted || row.SpamStatus == string(SpamStatusSpam) {
			if isLikelyOwnerTestMessage(row.Name, website, row.Text, row.GuestbookWebsiteURL) {
				continue
			}
			explicitSpam := row.SpamStatus == string(SpamStatusSpam)
			strongSignal := hasHighConfidenceDeletedSpamSignal(tokens)

			if !explicitSpam && !strongSignal {
				continue
			}
			if spamPerGB[row.GuestbookID] >= maxSourceSpamPerGuestbook {
				continue
			}
			key := seedSampleKey("seed:sourcedb", SpamStatusSpam, row.Name, row.Text)
			if templateCounts[key] >= maxDuplicateTemplateSeeds {
				continue
			}
			templateCounts[key]++
			spamPerGB[row.GuestbookID]++
			voteKey := key
			if templateCounts[key] > 1 {
				voteKey = fmt.Sprintf("%s#%d", key, templateCounts[key])
			}
			spamSeeds = append(spamSeeds, preparedSeedVote{
				VoteKey: voteKey,
				Label:   SpamStatusSpam,
				Name:    row.Name,
				Text:    row.Text,
			})
			continue
		}

		if !row.Deleted && row.Approved && row.SpamStatus != string(SpamStatusSuspected) && row.SpamStatus != string(SpamStatusSpam) {
			humanVerifiedHam := row.SpamStatus == string(SpamStatusHam) ||
				row.HasOwnerReply ||
				(row.ManuallyApproved && !hasHighConfidenceDeletedSpamSignal(tokens))
			if !humanVerifiedHam {
				continue
			}
			verifiedHamRows = append(verifiedHamRows, row)
			if hamPerGB[row.GuestbookID] >= maxSourceHamPerGuestbook {
				continue
			}
			key := seedSampleKey("seed:sourcedb", SpamStatusHam, row.Name, row.Text)
			if templateCounts[key] >= 1 {
				continue
			}
			templateCounts[key]++
			hamPerGB[row.GuestbookID]++
			hamSeeds = append(hamSeeds, preparedSeedVote{
				VoteKey: key,
				Label:   SpamStatusHam,
				Name:    row.Name,
				Text:    row.Text,
			})
		}
	}
	return spamSeeds, hamSeeds, verifiedHamRows
}

func applyPreparedSeedVotes(targetDB *gorm.DB, votes []preparedSeedVote) (applied int, skipped int, err error) {
	if len(votes) == 0 {
		return 0, 0, nil
	}
	err = writeTransaction(targetDB, func(tx *gorm.DB) error {
		for _, v := range votes {
			var existing int64
			if err := tx.Model(&SpamTrainingVote{}).Where("vote_key = ?", v.VoteKey).Count(&existing).Error; err != nil {
				return err
			}
			if existing > 0 {
				skipped++
				continue
			}
			tokens := tokenizeSpamInput(v.Name, v.Text)
			if len(tokens) == 0 {
				continue
			}
			if err := recordSpamVoteTx(tx, v.VoteKey, 0, spamBaselineOwnerID, tokens, v.Label); err != nil {
				return err
			}
			applied++
		}
		return nil
	})
	return applied, skipped, err
}

func cloneSpamModelIntoMemory(existingDB *gorm.DB) (*gorm.DB, error) {
	memDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		return nil, err
	}
	if err := memDB.AutoMigrate(&SpamModelStat{}, &SpamToken{}, &SpamTrainingVote{}); err != nil {
		return nil, err
	}
	if existingDB == nil {
		return memDB, nil
	}
	if existingDB.Migrator().HasTable(&SpamModelStat{}) {
		var stats []SpamModelStat
		if err := existingDB.Find(&stats).Error; err != nil {
			return nil, err
		}
		if len(stats) > 0 {
			if err := memDB.Create(&stats).Error; err != nil {
				return nil, err
			}
		}
	}
	if existingDB.Migrator().HasTable(&SpamToken{}) {
		var toks []SpamToken
		if err := existingDB.Find(&toks).Error; err != nil {
			return nil, err
		}
		for start := 0; start < len(toks); start += 500 {
			batch := toks[start:min(start+500, len(toks))]
			if err := memDB.Create(&batch).Error; err != nil {
				return nil, err
			}
		}
	}
	if existingDB.Migrator().HasTable(&SpamTrainingVote{}) {
		var votes []SpamTrainingVote
		if err := existingDB.Find(&votes).Error; err != nil {
			return nil, err
		}
		for start := 0; start < len(votes); start += 500 {
			batch := votes[start:min(start+500, len(votes))]
			if err := memDB.Create(&batch).Error; err != nil {
				return nil, err
			}
		}
	}
	return memDB, nil
}

func executeSpamSeed(targetPath string, sourcePath string, includeBaseline bool, dryRun bool) (spamSeedReport, error) {
	var report spamSeedReport
	if strings.TrimSpace(targetPath) == "" {
		return report, errors.New("--database is required")
	}
	if !includeBaseline && strings.TrimSpace(sourcePath) == "" {
		return report, errors.New("nothing to seed: enable --include-baseline or provide --source-db")
	}

	var votes []preparedSeedVote
	if includeBaseline {
		ds, err := loadEmbeddedSpamSeedDataset()
		if err != nil {
			return report, err
		}
		report.BaselineSpamCandidates = len(ds.Spam)
		report.BaselineHamCandidates = len(ds.Ham)
		votes = append(votes, buildBaselineSeedVotes(ds)...)
	}

	var sourceRows []sourceMessageRow
	var sourceSpamVotes []preparedSeedVote
	var verifiedHamRows []sourceMessageRow
	if strings.TrimSpace(sourcePath) != "" {
		if _, err := os.Stat(sourcePath); err != nil {
			return report, fmt.Errorf("source database: %w", err)
		}
		srcDB, err := openSQLiteForSeed(sourcePath, true)
		if err != nil {
			return report, fmt.Errorf("open source database: %w", err)
		}
		srcConn, err := srcDB.DB()
		if err != nil {
			return report, err
		}
		defer srcConn.Close()

		sourceRows, err = loadSourceMessages(srcDB)
		if err != nil {
			return report, err
		}
		var sourceHamVotes []preparedSeedVote
		sourceSpamVotes, sourceHamVotes, verifiedHamRows = extractCorpusFromSourceRows(sourceRows)
		report.SourceSpamCandidates = len(sourceSpamVotes)
		report.SourceHamCandidates = len(sourceHamVotes)
		votes = append(votes, sourceSpamVotes...)
		votes = append(votes, sourceHamVotes...)
	}

	var evalDB *gorm.DB
	if dryRun {
		var existingTarget *gorm.DB
		if _, statErr := os.Stat(targetPath); statErr == nil {
			var openErr error
			existingTarget, openErr = openSQLiteForSeed(targetPath, true)
			if openErr != nil {
				return report, fmt.Errorf("open target database (read-only): %w", openErr)
			}
			if conn, err := existingTarget.DB(); err == nil {
				defer conn.Close()
			}
		}
		memDB, err := cloneSpamModelIntoMemory(existingTarget)
		if err != nil {
			return report, err
		}
		if conn, err := memDB.DB(); err == nil {
			defer conn.Close()
		}
		applied, skipped, err := applyPreparedSeedVotes(memDB, votes)
		if err != nil {
			return report, err
		}
		report.AppliedNewVotes = applied
		report.SkippedExistingVotes = skipped
		evalDB = memDB
	} else {
		targetDB, err := openSQLiteForSeed(targetPath, false)
		if err != nil {
			return report, fmt.Errorf("open target database: %w", err)
		}
		conn, err := targetDB.DB()
		if err != nil {
			return report, err
		}
		defer conn.Close()

		if err := autoMigrateModels(targetDB); err != nil {
			return report, fmt.Errorf("migrate target database: %w", err)
		}
		applied, skipped, err := applyPreparedSeedVotes(targetDB, votes)
		if err != nil {
			return report, err
		}
		report.AppliedNewVotes = applied
		report.SkippedExistingVotes = skipped
		evalDB = targetDB
	}

	var stat SpamModelStat
	if lookup := evalDB.Where("admin_user_id = ?", spamBaselineOwnerID).Limit(1).Find(&stat); lookup.Error != nil {
		return report, lookup.Error
	}
	report.FinalSpamDocs = stat.SpamDocs
	report.FinalHamDocs = stat.HamDocs
	if err := evalDB.Model(&SpamToken{}).Where("admin_user_id = ?", spamBaselineOwnerID).Count(&report.DistinctTokens).Error; err != nil {
		return report, err
	}

	for _, s := range sourceSpamVotes {
		report.EvaluatedSpamCount++
		_, suspected, err := classifySubmissionSpam(evalDB, spamBaselineOwnerID, s.Name, s.Text)
		if err != nil {
			return report, err
		}
		if suspected {
			report.DetectedSpamCount++
		}
	}
	for _, h := range verifiedHamRows {
		report.EvaluatedVerifiedHam++
		_, suspected, err := classifySubmissionSpam(evalDB, spamBaselineOwnerID, h.Name, h.Text)
		if err != nil {
			return report, err
		}
		if suspected {
			report.FalsePositiveHamCount++
		}
	}
	for _, row := range sourceRows {
		if row.Deleted {
			continue
		}
		report.ActiveUnflaggedMessages++
		_, suspected, err := classifySubmissionSpam(evalDB, spamBaselineOwnerID, row.Name, row.Text)
		if err != nil {
			return report, err
		}
		if suspected {
			report.ActiveSuspectedInSource++
		}
	}

	return report, nil
}

func runSpamSeed(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("spam-seed", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	databasePath := fs.String("database", "", "Path to target SQLite database file (required)")
	sourceDBPath := fs.String("source-db", "", "Optional read-only Guestbooks SQLite database snapshot to extract training samples from")
	includeBaseline := fs.Bool("include-baseline", true, "Include embedded PII-free baseline spam/ham seed corpus")
	dryRun := fs.Bool("dry-run", false, "Simulate seeding and print evaluation stats without modifying --database")

	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("usage: guestbooks spam-seed --database <path> [--source-db <path>] [--include-baseline=true] [--dry-run]: %w", err)
	}
	if fs.NArg() > 0 {
		return fmt.Errorf("unexpected positional arguments: %v", fs.Args())
	}

	report, err := executeSpamSeed(*databasePath, *sourceDBPath, *includeBaseline, *dryRun)
	if err != nil {
		return err
	}

	mode := "APPLIED"
	if *dryRun {
		mode = "DRY-RUN (no database changes written)"
	}
	fmt.Fprintf(stdout, "Spam seed mode: %s\n", mode)
	fmt.Fprintf(stdout, "Baseline candidates: %d spam, %d ham\n", report.BaselineSpamCandidates, report.BaselineHamCandidates)
	if strings.TrimSpace(*sourceDBPath) != "" {
		fmt.Fprintf(stdout, "Source DB candidates: %d spam, %d ham\n", report.SourceSpamCandidates, report.SourceHamCandidates)
	}
	fmt.Fprintf(stdout, "Training votes: %d newly applied, %d already present\n", report.AppliedNewVotes, report.SkippedExistingVotes)
	fmt.Fprintf(stdout, "Model totals: %d spam docs, %d ham docs, %d distinct tokens\n",
		report.FinalSpamDocs, report.FinalHamDocs, report.DistinctTokens)
	if report.EvaluatedSpamCount > 0 || report.EvaluatedVerifiedHam > 0 {
		fmt.Fprintf(stdout, "Evaluation on source DB:\n")
		fmt.Fprintf(stdout, "  Extracted spam caught: %d / %d\n", report.DetectedSpamCount, report.EvaluatedSpamCount)
		fmt.Fprintf(stdout, "  Human-verified ham false positives: %d / %d\n", report.FalsePositiveHamCount, report.EvaluatedVerifiedHam)
		fmt.Fprintf(stdout, "  Active non-deleted messages matching spam threshold: %d / %d\n",
			report.ActiveSuspectedInSource, report.ActiveUnflaggedMessages)
	}
	return nil
}
