package main

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"math"
	"mojira/model"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	sq "github.com/Masterminds/squirrel"
	"github.com/lib/pq"
)

type DBClient struct {
	db             *sql.DB
	optionsCacheMu sync.RWMutex
	optionsCache   map[string]optionsCacheEntry
}

type optionsCacheEntry struct {
	options   []string
	expiresAt time.Time
}

func NewDBClient() (*DBClient, error) {
	log.Println("Connecting to database...")
	connStr := os.Getenv("DATABASE_URL")
	db, err := sql.Open("postgres", connStr)
	if err != nil {
		return nil, err
	}
	if err = db.Ping(); err != nil {
		return nil, err
	}
	return &DBClient{db: db, optionsCache: make(map[string]optionsCacheEntry)}, nil
}

func (c *DBClient) RunAllMigrations() error {
	entries, err := os.ReadDir("migrations")
	if err != nil {
		return err
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Name() < entries[j].Name()
	})

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".sql") {
			continue
		}
		log.Printf("Running migration: %s", e.Name())
		if err := c.RunMigration(filepath.Join("migrations", e.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (c *DBClient) RunMigration(filepath string) error {
	log.Printf("Running migration '%s'...\n", filepath)
	sqlBytes, err := os.ReadFile(filepath)
	if err != nil {
		return err
	}
	tx, err := c.db.Begin()
	if err != nil {
		return err
	}
	_, err = tx.Exec(string(sqlBytes))
	if err != nil {
		tx.Rollback()
		return err
	}
	err = tx.Commit()
	if err != nil {
		return err
	}
	log.Printf("Migration '%s' executed successfully\n", filepath)
	return nil
}

func (c *DBClient) GetAllIssues(limit int) ([]model.Issue, error) {
	rows, err := c.db.Query("SELECT key, summary, reporter_name, created_date FROM issue WHERE state = 'present' ORDER BY created_date DESC LIMIT $1", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var issues []model.Issue
	for rows.Next() {
		var issue model.Issue
		if err := rows.Scan(&issue.Key, &issue.Summary, &issue.ReporterName, &issue.CreatedDate); err != nil {
			return nil, err
		}
		issues = append(issues, issue)
	}
	err = rows.Err()
	if err != nil {
		return nil, err
	}
	return issues, nil
}

func (c *DBClient) SearchIssues(text string, limit int) ([]model.Issue, error) {
	// Disallow queries starting with "-" for performance reasons
	if strings.HasPrefix(strings.TrimSpace(text), "-") {
		return []model.Issue{}, nil
	}

	query := `(
			SELECT key, summary, created_date
			FROM issue
			WHERE state = 'present' AND to_tsvector('english', summary) @@ websearch_to_tsquery('english', $1)
			LIMIT $2
		)
		UNION
		(
			SELECT key, summary, created_date
			FROM issue
			WHERE state = 'present' AND to_tsvector('english', text) @@ websearch_to_tsquery('english', $1)
			LIMIT $2
		)
		ORDER BY created_date DESC
		LIMIT $2;`
	rows, err := c.db.Query(query, text, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var issues []model.Issue
	for rows.Next() {
		var issue model.Issue
		if err := rows.Scan(&issue.Key, &issue.Summary, &issue.CreatedDate); err != nil {
			return nil, err
		}
		issues = append(issues, issue)
	}
	err = rows.Err()
	if err != nil {
		return nil, err
	}
	return issues, nil
}

type IssueFilter struct {
	search          string
	summary         string
	project         string
	status          string
	confirmation    string
	resolution      string
	priority        string
	reporter        string
	assignee        string
	affectedVersion string
	fixVersion      string
	category        string
	label           string
	component       string
	platform        string
	area            string
	realmsPlatform  string
	createdFrom     string
	createdTo       string
	updatedFrom     string
	updatedTo       string
	resolvedFrom    string
	resolvedTo      string
	sort            string
	sortDir         string
}

func ParseIssueFilter(query url.Values) *IssueFilter {
	return &IssueFilter{
		search:          query.Get("search"),
		summary:         query.Get("summary"),
		project:         query.Get("project"),
		status:          query.Get("status"),
		confirmation:    query.Get("confirmation"),
		resolution:      query.Get("resolution"),
		priority:        query.Get("priority"),
		reporter:        query.Get("reporter"),
		assignee:        query.Get("assignee"),
		affectedVersion: query.Get("affected_version"),
		fixVersion:      query.Get("fix_version"),
		category:        query.Get("category"),
		label:           query.Get("label"),
		component:       query.Get("component"),
		platform:        query.Get("platform"),
		area:            query.Get("area"),
		realmsPlatform:  query.Get("realms_platform"),
		createdFrom:     query.Get("created_from"),
		createdTo:       query.Get("created_to"),
		updatedFrom:     query.Get("updated_from"),
		updatedTo:       query.Get("updated_to"),
		resolvedFrom:    query.Get("resolved_from"),
		resolvedTo:      query.Get("resolved_to"),
		sort:            query.Get("sort"),
		sortDir:         query.Get("sort_dir"),
	}
}

func (c *DBClient) FilterIssues(filter *IssueFilter, offset int, limit int) ([]model.Issue, int, error) {
	// Disallow queries starting with "-" for performance reasons
	if strings.HasPrefix(strings.TrimSpace(filter.search), "-") {
		return []model.Issue{}, 0, nil
	}

	b := sq.Select().From("issue").
		PlaceholderFormat(sq.Dollar).
		Where("state = 'present'")

	if filter.project != "" {
		b = b.Where("project = ?", filter.project)
	}
	if filter.status != "" {
		b = b.Where("status = ?", filter.status)
	}
	if filter.confirmation != "" {
		switch strings.ToLower(filter.confirmation) {
		case "any":
			b = b.Where("confirmation_status <> '' AND confirmation_status <> 'Unconfirmed'")
		default:
			b = b.Where("confirmation_status = ?", filter.confirmation)
		}
	}
	if filter.resolution != "" {
		switch strings.ToLower(filter.resolution) {
		case "any":
			b = b.Where("resolution <> ''")
		case "unresolved":
			b = b.Where("resolution = ''")
		default:
			b = b.Where("resolution = ?", filter.resolution)
		}
	}
	if filter.priority != "" {
		switch strings.ToLower(filter.priority) {
		case "none":
			b = b.Where("mojang_priority = ''")
		case "any":
			b = b.Where("mojang_priority <> ''")
		default:
			b = b.Where("mojang_priority = ?", filter.priority)
		}
	}
	if filter.reporter != "" {
		b = b.Where("LOWER(reporter_name) = LOWER(?)", filter.reporter)
	}
	if filter.assignee != "" {
		b = b.Where("LOWER(assignee_name) = LOWER(?)", filter.assignee)
	}
	if filter.affectedVersion != "" {
		b = b.Where("? = ANY(affected_versions)", filter.affectedVersion)
	}
	if filter.fixVersion != "" {
		b = b.Where("? = ANY(fix_versions)", filter.fixVersion)
	}
	if filter.category != "" {
		b = b.Where("? = ANY(category)", filter.category)
	}
	if filter.label != "" {
		b = b.Where("? = ANY(labels)", filter.label)
	}
	if filter.component != "" {
		b = b.Where("? = ANY(components)", filter.component)
	}
	if filter.platform != "" {
		b = b.Where("platform = ?", filter.platform)
	}
	if filter.area != "" {
		b = b.Where("area = ?", filter.area)
	}
	if filter.realmsPlatform != "" {
		b = b.Where("realms_platform = ?", filter.realmsPlatform)
	}
	if filter.summary != "" {
		b = b.Where("to_tsvector('english', summary) @@ websearch_to_tsquery('english', ?)", filter.summary)
	}
	if filter.search != "" {
		b = b.Where("to_tsvector('english', text) @@ websearch_to_tsquery('english', ?)", filter.search)
	}
	if filter.createdFrom != "" {
		b = b.Where("created_date >= (?::date::timestamp AT TIME ZONE 'UTC')", filter.createdFrom)
	}
	if filter.createdTo != "" {
		b = b.Where("created_date < ((?::date + 1)::timestamp AT TIME ZONE 'UTC')", filter.createdTo)
	}
	if filter.updatedFrom != "" {
		b = b.Where("updated_date >= (?::date::timestamp AT TIME ZONE 'UTC')", filter.updatedFrom)
	}
	if filter.updatedTo != "" {
		b = b.Where("updated_date < ((?::date + 1)::timestamp AT TIME ZONE 'UTC')", filter.updatedTo)
	}
	if filter.resolvedFrom != "" {
		b = b.Where("resolved_date >= (?::date::timestamp AT TIME ZONE 'UTC')", filter.resolvedFrom)
	}
	if filter.resolvedTo != "" {
		b = b.Where("resolved_date < ((?::date + 1)::timestamp AT TIME ZONE 'UTC')", filter.resolvedTo)
	}

	switch strings.ToLower(filter.sort) {
	case "updated":
		b = b.Where("updated_date IS NOT NULL")
	case "resolved":
		b = b.Where("resolved_date IS NOT NULL")
	}

	sortDir := `DESC`
	if strings.ToLower(filter.sortDir) == "asc" {
		sortDir = "ASC"
	}
	orderBy := "created_date " + sortDir
	switch strings.ToLower(filter.sort) {
	case "updated":
		orderBy = "updated_date " + sortDir
	case "resolved":
		orderBy = "resolved_date " + sortDir
	case "priority":
		orderBy = "mojang_priority_rank " + sortDir + ", created_date DESC"
	case "votes":
		orderBy = "total_votes " + sortDir + ", created_date DESC"
	case "comments":
		orderBy = "comment_count " + sortDir + ", created_date DESC"
	case "duplicates":
		orderBy = "duplicate_count " + sortDir + ", created_date DESC"
	}

	query, args, err := b.Columns("key, summary, status, resolution, confirmation_status, reporter_avatar, reporter_name, assignee_avatar, assignee_name, created_date, updated_date, resolved_date, total_votes").
		OrderBy(orderBy).
		Offset(uint64(offset)).Limit(uint64(limit)).
		ToSql()
	if err != nil {
		return nil, 0, err
	}
	rows, err := c.db.Query(query, args...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	var issues []model.Issue
	for rows.Next() {
		var issue model.Issue
		if err := rows.Scan(&issue.Key, &issue.Summary, &issue.Status, &issue.Resolution, &issue.ConfirmationStatus, &issue.ReporterAvatar, &issue.ReporterName, &issue.AssigneeAvatar, &issue.AssigneeName, &issue.CreatedDate, &issue.UpdatedDate, &issue.ResolvedDate, &issue.Votes); err != nil {
			return nil, 0, err
		}
		issues = append(issues, issue)
	}
	err = rows.Err()
	if err != nil {
		return nil, 0, err
	}

	var count int
	if filter.search == "" && filter.summary == "" && strings.ToLower(filter.confirmation) != "any" && strings.ToLower(filter.resolution) != "any" && filter.priority == "" && filter.reporter == "" && filter.assignee == "" && filter.affectedVersion == "" && filter.fixVersion == "" && filter.category == "" && filter.label == "" && filter.component == "" && filter.platform == "" && filter.area == "" && filter.realmsPlatform == "" && filter.createdFrom == "" && filter.createdTo == "" && filter.updatedFrom == "" && filter.updatedTo == "" && filter.resolvedFrom == "" && filter.resolvedTo == "" && strings.ToLower(filter.sort) != "updated" && strings.ToLower(filter.sort) != "resolved" {
		countRow := c.db.QueryRow(`SELECT COALESCE(SUM(count), 0) FROM issue_count WHERE ($1 = '' OR project = $1) AND ($2 = '' OR status = $2) AND ($3 = '' OR confirmation_status = $3) AND ($4 = '' OR resolution = $4 OR (resolution = '' AND $4 = 'Unresolved'))`, filter.project, filter.status, filter.confirmation, filter.resolution)
		err = countRow.Scan(&count)
		if err != nil {
			return nil, 0, err
		}
	} else {
		countQuery, countArgs, err := b.Columns("COUNT(*)").ToSql()
		if err != nil {
			return nil, 0, err
		}
		countRow := c.db.QueryRow(countQuery, countArgs...)
		err = countRow.Scan(&count)
		if err != nil {
			return nil, 0, err
		}
	}
	return issues, count, nil
}

func (c *DBClient) GetIssueFilterOptions(filter string) ([]string, error) {
	c.optionsCacheMu.RLock()
	cached, ok := c.optionsCache[filter]
	c.optionsCacheMu.RUnlock()
	if ok && time.Now().Before(cached.expiresAt) {
		return append([]string(nil), cached.options...), nil
	}

	var query string
	switch filter {
	case "category":
		query = `SELECT DISTINCT value FROM issue CROSS JOIN LATERAL unnest(category) AS filter_values(value) WHERE state = 'present' AND value <> '' ORDER BY value`
	case "component":
		query = `SELECT DISTINCT value FROM issue CROSS JOIN LATERAL unnest(components) AS filter_values(value) WHERE state = 'present' AND value <> '' ORDER BY value`
	case "area":
		query = `SELECT DISTINCT area FROM issue WHERE state = 'present' AND area <> '' ORDER BY area`
	case "platform":
		query = `SELECT DISTINCT platform FROM issue WHERE state = 'present' AND platform <> '' ORDER BY platform`
	default:
		return nil, nil
	}
	rows, err := c.db.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var options []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, err
		}
		options = append(options, value)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	c.optionsCacheMu.Lock()
	c.optionsCache[filter] = optionsCacheEntry{
		options:   append([]string(nil), options...),
		expiresAt: time.Now().Add(5 * time.Minute),
	}
	c.optionsCacheMu.Unlock()
	return options, nil
}

type ProjectStats struct {
	Unresolved         int
	Unconfirmed        int
	TotalReported      int
	ReportedLast30Days int
	TotalFixed         int
	FixedLast30Days    int
}

func (c *DBClient) GetProjectStats(project string) (ProjectStats, error) {
	var stats ProjectStats
	row := c.db.QueryRow(`
		SELECT
			COALESCE((SELECT SUM(count) FROM issue_count WHERE project = $1 AND resolution = ''), 0),
			COALESCE((SELECT SUM(count) FROM issue_count WHERE project = $1 AND resolution = '' AND confirmation_status = 'Unconfirmed'), 0),
			COALESCE((SELECT SUM(count) FROM issue_count WHERE project = $1), 0),
			(SELECT COUNT(*) FROM issue WHERE state = 'present' AND project = $1 AND created_date >= NOW() - INTERVAL '30 days'),
			COALESCE((SELECT SUM(count) FROM issue_count WHERE project = $1 AND resolution = 'Fixed'), 0),
			(SELECT COUNT(*) FROM issue WHERE state = 'present' AND project = $1 AND resolution = 'Fixed' AND resolved_date >= NOW() - INTERVAL '30 days')
	`, project)
	err := row.Scan(&stats.Unresolved, &stats.Unconfirmed, &stats.TotalReported, &stats.ReportedLast30Days, &stats.TotalFixed, &stats.FixedLast30Days)
	return stats, err
}

func (c *DBClient) GetIssueByReporter(reporter string, limit int) ([]model.Issue, error) {
	rows, err := c.db.Query(`SELECT key, summary, status, resolution, confirmation_status, reporter_avatar, reporter_name, created_date FROM issue WHERE state = 'present' AND LOWER(reporter_name) = LOWER($1) ORDER BY created_date DESC LIMIT $2`, reporter, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var issues []model.Issue
	for rows.Next() {
		var issue model.Issue
		if err := rows.Scan(&issue.Key, &issue.Summary, &issue.Status, &issue.Resolution, &issue.ConfirmationStatus, &issue.ReporterAvatar, &issue.ReporterName, &issue.CreatedDate); err != nil {
			return nil, err
		}
		issues = append(issues, issue)
	}
	err = rows.Err()
	if err != nil {
		return nil, err
	}
	return issues, nil
}

func (c *DBClient) GetIssueByAssignee(assignee string, limit int) ([]model.Issue, error) {
	rows, err := c.db.Query(`SELECT key, summary, status, resolution, confirmation_status, assignee_avatar, assignee_name, created_date FROM issue WHERE state = 'present' AND LOWER(assignee_name) = LOWER($1) ORDER BY created_date DESC LIMIT $2`, assignee, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var issues []model.Issue
	for rows.Next() {
		var issue model.Issue
		if err := rows.Scan(&issue.Key, &issue.Summary, &issue.Status, &issue.Resolution, &issue.ConfirmationStatus, &issue.AssigneeAvatar, &issue.AssigneeName, &issue.CreatedDate); err != nil {
			return nil, err
		}
		issues = append(issues, issue)
	}
	err = rows.Err()
	if err != nil {
		return nil, err
	}
	return issues, nil
}

func (c *DBClient) GetIssueForSync(key string) (*model.Issue, error) {
	row := c.db.QueryRow("SELECT synced_date FROM issue WHERE key = $1", key)
	var issue model.Issue
	issue.Key = key
	err := row.Scan(&issue.SyncedDate)
	if err != nil {
		return nil, err
	}
	return &issue, nil
}

func (c *DBClient) GetIssueByKey(key string) (*model.Issue, error) {
	row := c.db.QueryRow("SELECT summary, creator_name, creator_avatar, reporter_name, reporter_avatar, assignee_name, assignee_avatar, description, environment, labels, created_date, updated_date, resolved_date, status, confirmation_status, resolution, affected_versions, fix_versions, category, mojang_priority, area, components, ado, platform, os_version, realms_platform, votes, legacy_votes, synced_date, state FROM issue WHERE key = $1", key)
	var state string
	var issue model.Issue
	issue.Key = key
	err := row.Scan(&issue.Summary, &issue.CreatorName, &issue.CreatorAvatar, &issue.ReporterName, &issue.ReporterAvatar, &issue.AssigneeName, &issue.AssigneeAvatar, &issue.Description, &issue.Environment, pq.Array(&issue.Labels), &issue.CreatedDate, &issue.UpdatedDate, &issue.ResolvedDate, &issue.Status, &issue.ConfirmationStatus, &issue.Resolution, pq.Array(&issue.AffectedVersions), pq.Array(&issue.FixVersions), pq.Array(&issue.Category), &issue.MojangPriority, &issue.Area, pq.Array(&issue.Components), &issue.ADO, &issue.Platform, &issue.OSVersion, &issue.RealmsPlatform, &issue.Votes, &issue.LegacyVotes, &issue.SyncedDate, &state)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, model.ErrIssueNotStored
		}
		return nil, err
	}
	if state == "removed" {
		return nil, model.ErrIssueRemoved
	}
	comments := []model.Comment{}
	rows, err := c.db.Query(`SELECT comment_id, legacy_id, date, author_name, author_avatar, adf_comment FROM comment WHERE issue_key = $1 ORDER BY date ASC`, key)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var cmt model.Comment
			err := rows.Scan(&cmt.Id, &cmt.LegacyId, &cmt.Date, &cmt.AuthorName, &cmt.AuthorAvatar, &cmt.AdfComment)
			if err != nil {
				return nil, err
			}
			cmt.Issue = &issue
			comments = append(comments, cmt)
		}
	}
	issue.Comments = comments
	links := []model.IssueLink{}
	rows, err = c.db.Query(`SELECT type, other_key, other_summary, other_status FROM issue_link WHERE issue_key = $1`, key)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var l model.IssueLink
			err := rows.Scan(&l.Type, &l.OtherKey, &l.OtherSummary, &l.OtherStatus)
			if err != nil {
				return nil, err
			}
			links = append(links, l)
		}
	}
	issue.Links = links
	attachments := []model.Attachment{}
	rows, err = c.db.Query(`SELECT attachment_id, filename, author_name, author_avatar, created_date, size, mime_type FROM attachment WHERE issue_key = $1`, key)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var a model.Attachment
			err := rows.Scan(&a.Id, &a.Filename, &a.AuthorName, &a.AuthorAvatar, &a.CreatedDate, &a.Size, &a.MimeType)
			if err != nil {
				return nil, err
			}
			attachments = append(attachments, a)
		}
	}
	issue.Attachments = attachments
	return &issue, nil
}

func (c *DBClient) GetCommentsByUser(name string, offset int, limit int) ([]model.Comment, error) {
	comments := []model.Comment{}
	query := `SELECT c.issue_key, c.comment_id, c.legacy_id, c.date, c.author_name, c.author_avatar, c.adf_comment
		FROM comment c
		JOIN issue i ON c.issue_key = i.key
		WHERE LOWER(c.author_name) = LOWER($1) AND i.state = 'present'
		ORDER BY c.date DESC
		OFFSET $2 LIMIT $3;`
	rows, err := c.db.Query(query, name, offset, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cmt model.Comment
		var issueKey string
		err := rows.Scan(&issueKey, &cmt.Id, &cmt.LegacyId, &cmt.Date, &cmt.AuthorName, &cmt.AuthorAvatar, &cmt.AdfComment)
		if err != nil {
			return nil, err
		}
		cmt.Issue = &model.Issue{Key: issueKey}
		comments = append(comments, cmt)
	}
	err = rows.Err()
	if err != nil {
		return nil, err
	}
	return comments, nil
}

func (c *DBClient) UpdateIssue(ctx context.Context, issue *model.Issue) error {
	if issue.Partial {
		return errors.New("tried to insert a partial issue")
	}
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := c.updateIssueImpl(tx, issue); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (c *DBClient) updateIssueImpl(tx *sql.Tx, issue *model.Issue) error {
	var textParts []string
	if issue.Summary != "" {
		textParts = append(textParts, issue.Summary)
	}
	if issue.Description != "" {
		textParts = append(textParts, model.ExtractPlainTextFromADF(issue.Description))
	}
	if issue.Environment != "" {
		textParts = append(textParts, model.ExtractPlainTextFromADF(issue.Environment))
	}
	for _, cmt := range issue.Comments {
		if cmt.AdfComment != "" {
			textParts = append(textParts, model.ExtractPlainTextFromADF(cmt.AdfComment))
		}
	}
	text := strings.Join(textParts, "\n")
	duplicateCount := 0
	for _, l := range issue.Links {
		if l.Type == "is duplicated by" {
			duplicateCount += 1
		}
	}

	_, err := tx.Exec(`INSERT INTO issue (key, creator_name, creator_avatar, synced_date, state) VALUES ($1, '', '', NOW(), 'present') ON CONFLICT DO NOTHING`, issue.Key)
	if err != nil {
		return err
	}
	query := `UPDATE issue SET summary = $2, reporter_name = $3, reporter_avatar = $4, assignee_name = $5, assignee_avatar = $6, description = $7, environment = $8, labels = $9, created_date = $10, updated_date = $11, resolved_date = $12, status = $13, confirmation_status = $14, resolution = $15, affected_versions = $16, fix_versions = $17, category = $18, mojang_priority = $19, area = $20, components = $21, ado = $22, platform = $23, os_version = $24, realms_platform = $25, votes = $26, text = $27, comment_count = $28, duplicate_count = $29, synced_date = $30, state = 'present' WHERE key = $1`
	_, err = tx.Exec(query, issue.Key, issue.Summary, issue.ReporterName, issue.ReporterAvatar, issue.AssigneeName, issue.AssigneeAvatar, issue.Description, issue.Environment, pq.Array(issue.Labels), issue.CreatedDate, issue.UpdatedDate, issue.ResolvedDate, issue.Status, issue.ConfirmationStatus, issue.Resolution, pq.Array(issue.AffectedVersions), pq.Array(issue.FixVersions), pq.Array(issue.Category), issue.MojangPriority, issue.Area, pq.Array(issue.Components), issue.ADO, issue.Platform, issue.OSVersion, issue.RealmsPlatform, issue.Votes, text, len(issue.Comments), duplicateCount, issue.SyncedDate)
	if err != nil {
		return errors.New("failed to update issue: " + err.Error())
	}

	commentIDs := make([]string, 0, len(issue.Comments))
	for _, cmt := range issue.Comments {
		commentIDs = append(commentIDs, cmt.Id)
	}
	if len(commentIDs) > 0 {
		_, err = tx.Exec(`DELETE FROM comment WHERE issue_key = $1 AND comment_id <> ALL($2)`, issue.Key, pq.Array(commentIDs))
		if err != nil {
			return errors.New("failed to delete removed comments: " + err.Error())
		}
	} else {
		_, err = tx.Exec(`DELETE FROM comment WHERE issue_key = $1`, issue.Key)
		if err != nil {
			return errors.New("failed to delete removed comments: " + err.Error())
		}
	}
	for _, cmt := range issue.Comments {
		result, err := tx.Exec(`UPDATE comment SET date = $3, author_name = $4, author_avatar = $5, adf_comment = $6 WHERE issue_key = $1 AND comment_id = $2`, issue.Key, cmt.Id, cmt.Date, cmt.AuthorName, cmt.AuthorAvatar, cmt.AdfComment)
		if err != nil {
			return errors.New("failed to update comment: " + err.Error())
		}
		rowsAffected, err := result.RowsAffected()
		if err != nil {
			return errors.New("failed to inspect comment update: " + err.Error())
		}
		if rowsAffected == 0 {
			_, err = tx.Exec(`INSERT INTO comment (issue_key, comment_id, date, author_name, author_avatar, adf_comment) VALUES ($1, $2, $3, $4, $5, $6)`, issue.Key, cmt.Id, cmt.Date, cmt.AuthorName, cmt.AuthorAvatar, cmt.AdfComment)
			if err != nil {
				return errors.New("failed to insert comment: " + err.Error())
			}
		}
	}

	_, err = tx.Exec(`DELETE FROM issue_link WHERE issue_key = $1`, issue.Key)
	if err != nil {
		return errors.New("failed to delete issue links: " + err.Error())
	}
	for _, l := range issue.Links {
		_, err = tx.Exec(`INSERT INTO issue_link (issue_key, type, other_key, other_summary, other_status) VALUES ($1, $2, $3, $4, $5)`, issue.Key, l.Type, l.OtherKey, l.OtherSummary, l.OtherStatus)
		if err != nil {
			return errors.New("failed to insert issue_link: " + err.Error())
		}
	}

	_, err = tx.Exec(`DELETE FROM attachment WHERE issue_key = $1`, issue.Key)
	if err != nil {
		return errors.New("failed to delete attachments: " + err.Error())
	}
	for _, a := range issue.Attachments {
		_, err = tx.Exec(`INSERT INTO attachment (issue_key, attachment_id, filename, author_name, author_avatar, created_date, size, mime_type) VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, issue.Key, a.Id, a.Filename, a.AuthorName, a.AuthorAvatar, a.CreatedDate, a.Size, a.MimeType)
		if err != nil {
			return errors.New("failed to insert attachment: " + err.Error())
		}
	}

	return nil
}

func (c *DBClient) MarkIssueRemoved(key string) error {
	query := `UPDATE issue SET state = 'removed' WHERE key = $1`
	_, err := c.db.Exec(query, key)
	if err != nil {
		return errors.New("failed to mark issue as removed: " + err.Error())
	}
	return nil
}

func (c *DBClient) QueueIssueKeys(keys []string, priority int, reason string) ([]string, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	query := `
		WITH new_keys AS (
			SELECT k AS issue_key
			FROM UNNEST($1::text[]) AS k
			WHERE
				NOT EXISTS (SELECT 1 FROM sync_queue q WHERE q.issue_key = k)
				AND NOT EXISTS (SELECT 1 FROM issue i WHERE i.key = k AND i.synced_date >= NOW() - INTERVAL '15 minutes')
		)
		INSERT INTO sync_queue (issue_key, priority, reason)
		SELECT issue_key, $2, $3 FROM new_keys
		RETURNING issue_key
	`
	rows, err := c.db.Query(query, pq.Array(keys), priority, reason)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		result = append(result, key)
	}
	err = rows.Err()
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (c *DBClient) PeekQueuedIssues(ctx context.Context, limit int) ([]string, error) {
	query := `SELECT issue_key
		FROM sync_queue
		WHERE retry_after <= NOW()
		ORDER BY priority DESC, failed_count ASC, queued_date ASC
		LIMIT $1`
	rows, err := c.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	if err != nil {
		return nil, err
	}
	return keys, nil
}

func (c *DBClient) PeekFutureVersionIssues(ctx context.Context, limit int) ([]string, error) {
	query := `SELECT key
		FROM issue
		WHERE EXISTS (
			SELECT 1 FROM unnest(fix_versions) AS v
			WHERE v LIKE 'Future%'
		)
		LIMIT $1`
	rows, err := c.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	err = rows.Err()
	if err != nil {
		return nil, err
	}
	return keys, nil
}

func (c *DBClient) RetryQueuedIssue(ctx context.Context, key string) error {
	tx, err := c.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var failedCount int
	var priority int
	query := `SELECT failed_count, priority FROM sync_queue WHERE issue_key = $1 FOR UPDATE`
	err = tx.QueryRowContext(ctx, query, key).Scan(&failedCount, &priority)
	if err != nil {
		return err
	}

	failedCount += 1
	if failedCount > 4 && priority < 10 {
		_, err = tx.ExecContext(ctx, `DELETE FROM sync_queue WHERE issue_key = $1`, key)
	} else {
		// Delay will be: 2m, 4m, 8m, 16m, 16m, 16m, ...
		delay := time.Duration(math.Pow(2, float64(min(4, failedCount)))) * time.Minute
		retryAfter := time.Now().Add(delay)
		_, err = tx.ExecContext(ctx, `
			UPDATE sync_queue
			SET 
				failed_count = $2,
				queued_date = NOW(),
				retry_after = $3
			WHERE issue_key = $1
		`, key, failedCount, retryAfter)
	}
	if err != nil {
		return err
	}

	return tx.Commit()
}

func (c *DBClient) DeleteQueuedIssue(ctx context.Context, key string) error {
	query := `DELETE FROM sync_queue WHERE issue_key = $1`
	_, err := c.db.ExecContext(ctx, query, key)
	return err
}

func (c *DBClient) GetQueueSize(ctx context.Context) (int, error) {
	row := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_queue`)
	var count int
	err := row.Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

type SyncOutage struct {
	NewCount    int
	UpdateCount int
}

func (c *DBClient) GetSyncOutage(ctx context.Context) (*SyncOutage, error) {
	row := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_queue WHERE reason = 'update-feed'`)
	var totalCount int
	err := row.Scan(&totalCount)
	if err != nil {
		return nil, err
	}

	row = c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_queue WHERE reason = 'update-feed'
		AND NOT EXISTS (SELECT 1 FROM issue WHERE key = sync_queue.issue_key)`)
	var newCount int
	err = row.Scan(&newCount)
	if err != nil {
		return nil, err
	}

	if newCount < 50 {
		return nil, nil
	}
	return &SyncOutage{NewCount: newCount, UpdateCount: totalCount - newCount}, nil
}

type QueueRow struct {
	Key         string
	QueuedDate  *time.Time
	Priority    int
	Reason      string
	FailedCount int
	RetryAfter  *time.Time
}

func (c *DBClient) GetQueue(ctx context.Context) ([]QueueRow, int, error) {
	rows, err := c.db.QueryContext(ctx, `SELECT issue_key, queued_date, priority, reason, failed_count, retry_after FROM sync_queue ORDER BY priority DESC, queued_date ASC LIMIT 100`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var queue []QueueRow
	for rows.Next() {
		var q QueueRow
		if err := rows.Scan(&q.Key, &q.QueuedDate, &q.Priority, &q.Reason, &q.FailedCount, &q.RetryAfter); err != nil {
			return nil, 0, err
		}
		queue = append(queue, q)
	}
	err = rows.Err()
	if err != nil {
		return nil, 0, err
	}
	count, err := c.GetQueueSize(ctx)
	if err != nil {
		return nil, 0, err
	}
	return queue, count, nil
}

func (c *DBClient) RefreshCountView() error {
	_, err := c.db.Exec(`REFRESH MATERIALIZED VIEW CONCURRENTLY issue_count`)
	return err
}
