package main

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"html/template"
	"log"
	"maps"
	"mojira/model"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

//go:embed openapi.yaml
var openAPISpec []byte

var issuePageSize = 50
var maxUserComments = 20
var moreFilters = []string{"status", "priority", "category", "area", "component", "platform", "realms_platform", "created_date", "updated_date", "resolved_date"}

func render(w http.ResponseWriter, name string, data any) {
	if !strings.HasSuffix(name, ".html") {
		name = fmt.Sprintf("%s.html", name)
	}

	tmpl, err := template.New(filepath.Base(name)).Funcs(template.FuncMap{
		"projectIds": func() []string { return model.ProjectIds },
		"formatTime": formatTime,
		"previewADF": func(adf string) string {
			text := model.ExtractPlainTextFromADF(adf)
			if len(text) > 200 {
				return text[:200] + "..."
			}
			return text
		},
		"icon": icon,
		"join": func(arr []string) string {
			return strings.Join(arr, ", ")
		},
		"add": func(a int, b int) int {
			return a + b
		},
		"urlPathEscape": url.PathEscape,
	}).ParseFiles("templates/base.html", "templates/common.html", fmt.Sprintf("templates/%s", name))
	if err != nil {
		log.Printf("[ERROR] Failed to parse template %s: %s", name, err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	var body bytes.Buffer
	if err := tmpl.Execute(&body, data); err != nil {
		log.Printf("[ERROR] Failed to execute template %s: %s", name, err)
		http.Error(w, "Internal Server Error", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if _, err := w.Write(body.Bytes()); err != nil {
		log.Printf("[ERROR] Failed to write rendered template %s: %s", name, err)
	}
}

func staticHandler(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/static/")
	filePath := filepath.Join("static", path)
	f, err := os.Open(filePath)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()

	fi, err := f.Stat()
	if err != nil || fi.IsDir() {
		http.NotFound(w, r)
		return
	}

	etag := fmt.Sprintf(`W/"%x-%x"`, fi.ModTime().Unix(), fi.Size())
	w.Header().Set("ETag", etag)
	if match := r.Header.Get("If-None-Match"); match != "" && match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}

	if strings.HasSuffix(r.URL.Path, ".png") || strings.HasSuffix(r.URL.Path, ".svg") {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}

	http.ServeContent(w, r, fi.Name(), fi.ModTime(), f)
}

func issueRedirectHandler(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	w.Header().Set("Location", fmt.Sprintf("/%s", key))
	w.WriteHeader(301)
}

func indexHandler(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		filter := ParseIssueFilter(query)
		dateFilters := []map[string]string{}
		for _, field := range []string{"created", "updated", "resolved"} {
			name := field + "_date"
			from, to := query.Get(field+"_from"), query.Get(field+"_to")
			if from == "" && to == "" && query.Get(name) != "1" && query.Get("more") != name {
				continue
			}
			query.Set(name, "1")
			dateFilters = append(dateFilters, map[string]string{
				"Field": field,
				"Label": strings.ToUpper(field[:1]) + field[1:],
				"From":  from,
				"To":    to,
			})
		}
		more := query.Get("more")
		if !slices.Contains(moreFilters, more) {
			more = ""
		}
		moreSelectTrigger := r.Header.Get("HX-Trigger") == "more-select"
		page, err := strconv.Atoi(query.Get("page"))
		if err != nil || moreSelectTrigger {
			page = 1
		}
		page = max(page, 1)
		offset := (page - 1) * issuePageSize

		t0 := time.Now()
		issues, count, err := service.db.FilterIssues(filter, offset, issuePageSize)
		t1 := time.Now()
		if t1.Sub(t0) > time.Duration(4)*time.Second {
			log.Printf("[WARNING] Slow filter! %s: project=%s status=%s confirmation=%s resolution=%s priority=%s sort=%s search=%s", t1.Sub(t0), filter.project, filter.status, filter.confirmation, filter.resolution, filter.priority, filter.sort, filter.search)
		}
		if err != nil {
			log.Printf("[ERROR] FilterIssues: %s", err)
			issues = []model.Issue{}
		}

		outage, err := service.db.GetSyncOutage(r.Context())
		if err != nil {
			log.Printf("[ERROR] GetQueueSize: %s", err)
		}

		if r.Header.Get("Hx-Request") != "" {
			filtered := url.Values{}
			for k, v := range query {
				if len(v) > 0 && v[0] != "" {
					filtered[k] = v
				}
			}
			if page > 1 {
				filtered["page"] = []string{strconv.Itoa(page)}
			} else {
				filtered["page"] = nil
			}
			u := *r.URL
			u.RawQuery = filtered.Encode()
			w.Header().Add("Hx-Replace-Url", u.String())
		}
		queryMap := make(map[string]string)
		for k, v := range query {
			if len(v) > 0 {
				queryMap[k] = v[0]
			}
		}
		getFilterOptions := func(name string) []string {
			if more != name && query.Get(name) == "" {
				return nil
			}
			options, err := service.db.GetIssueFilterOptions(name)
			if err != nil {
				log.Printf("[ERROR] GetIssueFilterOptions(%s): %s", name, err)
				return nil
			}
			return options
		}
		hasMoreFilters := false
		for _, name := range moreFilters {
			if more != name && query.Get(name) == "" {
				hasMoreFilters = true
				break
			}
		}
		render(w, "pages/index", map[string]any{
			"Issues":           issues,
			"DateFilters":      dateFilters,
			"Count":            count,
			"Query":            queryMap,
			"Page":             page,
			"Outage":           outage,
			"More":             more,
			"SwapFilters":      moreSelectTrigger,
			"HasMoreFilters":   hasMoreFilters,
			"CategoryOptions":  getFilterOptions("category"),
			"ComponentOptions": getFilterOptions("component"),
			"AreaOptions":      getFilterOptions("area"),
			"PlatformOptions":  getFilterOptions("platform"),
		})
	}
}

type atomLink struct {
	Href string `xml:"href,attr"`
	Rel  string `xml:"rel,attr,omitempty"`
	Type string `xml:"type,attr,omitempty"`
}

type atomEntry struct {
	Title     string    `xml:"title"`
	ID        string    `xml:"id"`
	Updated   time.Time `xml:"updated"`
	Published time.Time `xml:"published"`
	Link      atomLink  `xml:"link"`
	Summary   string    `xml:"summary"`
}

type atomFeed struct {
	XMLName xml.Name    `xml:"http://www.w3.org/2005/Atom feed"`
	Title   string      `xml:"title"`
	ID      string      `xml:"id"`
	Updated time.Time   `xml:"updated"`
	Links   []atomLink  `xml:"link"`
	Entries []atomEntry `xml:"entry"`
}

func cloneURLValues(values url.Values) url.Values {
	clone := make(url.Values, len(values))
	for key, entries := range values {
		clone[key] = append([]string(nil), entries...)
	}
	return clone
}

func feedHandler(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		filter := ParseIssueFilter(query)
		limit, err := strconv.Atoi(query.Get("limit"))
		if err != nil {
			limit = issuePageSize
		}
		limit = min(max(limit, 1), 100)
		page, err := strconv.Atoi(query.Get("page"))
		if err != nil {
			page = 1
		}
		page = max(page, 1)

		issues, count, err := service.db.FilterIssues(filter, (page-1)*limit, limit)
		if err != nil {
			log.Printf("[ERROR] AtomFeed: %s", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}

		feedQuery := cloneURLValues(query)
		feedQuery.Set("limit", strconv.Itoa(limit))
		feedQuery.Set("page", strconv.Itoa(page))
		feedURL := "https://mojira.dev/feed?" + feedQuery.Encode()
		feedIDQuery := cloneURLValues(query)
		feedIDQuery.Del("limit")
		feedIDQuery.Del("page")
		feedID := "https://mojira.dev/feed"
		if encoded := feedIDQuery.Encode(); encoded != "" {
			feedID += "?" + encoded
		}
		feed := atomFeed{
			Title: "mojira.dev",
			ID:    feedID,
			Links: []atomLink{{Href: feedURL, Rel: "self", Type: "application/atom+xml"}},
		}
		if page > 1 {
			previousQuery := cloneURLValues(feedQuery)
			previousQuery.Set("page", strconv.Itoa(page-1))
			feed.Links = append(feed.Links, atomLink{Href: "https://mojira.dev/feed?" + previousQuery.Encode(), Rel: "previous"})
		}
		if page*limit < count {
			nextQuery := cloneURLValues(feedQuery)
			nextQuery.Set("page", strconv.Itoa(page+1))
			feed.Links = append(feed.Links, atomLink{Href: "https://mojira.dev/feed?" + nextQuery.Encode(), Rel: "next"})
		}

		for _, issue := range issues {
			updated := issue.CreatedDate
			if issue.UpdatedDate != nil {
				updated = issue.UpdatedDate
			}
			published := issue.CreatedDate
			if strings.ToLower(filter.sort) == "updated" && issue.UpdatedDate != nil {
				published = issue.UpdatedDate
			}
			if strings.ToLower(filter.sort) == "resolved" && issue.ResolvedDate != nil {
				published = issue.ResolvedDate
				updated = issue.ResolvedDate
			}
			issueURL := "https://mojira.dev/" + url.PathEscape(issue.Key)
			feed.Entries = append(feed.Entries, atomEntry{
				Title:     "[" + issue.Key + "] " + issue.Summary,
				ID:        issueURL,
				Updated:   updated.UTC(),
				Published: published.UTC(),
				Link:      atomLink{Href: issueURL},
				Summary:   issue.Summary,
			})
			if updated.After(feed.Updated) {
				feed.Updated = updated.UTC()
			}
		}

		body, err := xml.MarshalIndent(feed, "", "  ")
		if err != nil {
			log.Printf("[ERROR] Encode feed: %s", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/atom+xml; charset=utf-8")
		w.Write([]byte(xml.Header))
		w.Write(body)
	}
}

func issueHandler(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		project := strings.ToUpper(r.PathValue("project"))
		index := r.PathValue("index")
		key := fmt.Sprintf("%s-%s", project, index)
		issue, err := service.GetIssue(r.Context(), key)
		if err != nil {
			if errors.Is(err, model.ErrIssueRemoved) {
				render(w, "pages/issue_removed", map[string]any{
					"Key":           key,
					"ActiveProject": project,
				})
				return
			}
			render(w, "pages/issue_not_found", map[string]any{
				"Key":           key,
				"ActiveProject": project,
			})
			return
		}
		render(w, "pages/issue", map[string]any{
			"Issue":         issue,
			"ActiveProject": project,
		})
	}
}

func projectHandler(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		project := strings.ToUpper(r.PathValue("project"))
		projectName := model.ProjectNames[project]
		if projectName == "" {
			render(w, "pages/project_not_found", map[string]any{
				"Project": project,
			})
			return
		}
		stats, err := service.db.GetProjectStats(project)
		if err != nil {
			log.Printf("[ERROR] GetProjectStats (%s): %s", project, err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		newFilter := &IssueFilter{project: project, resolution: "Unresolved"}
		newIssues, _, err := service.db.FilterIssues(newFilter, 0, 10)
		if err != nil {
			log.Printf("[ERROR] FilterIssues (project %s, unresolved): %s", project, err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		fixedFilter := &IssueFilter{project: project, resolution: "Fixed", sort: "Resolved"}
		fixedIssues, _, err := service.db.FilterIssues(fixedFilter, 0, 10)
		if err != nil {
			log.Printf("[ERROR] FilterIssues (project %s, fixed): %s", project, err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		render(w, "pages/project", map[string]any{
			"Project":       project,
			"ProjectName":   projectName,
			"ActiveProject": project,
			"Stats":         stats,
			"NewIssues":     newIssues,
			"FixedIssues":   fixedIssues,
		})
	}
}

func userHandler(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userName := r.PathValue("name")
		assignedIssues, err := service.db.GetIssueByAssignee(userName, 10)
		if err != nil {
			log.Printf("[ERROR] GetIssueByAssignee: %s", err)
			assignedIssues = []model.Issue{}
		}
		reportedIssues, err := service.db.GetIssueByReporter(userName, 10)
		if err != nil {
			log.Printf("[ERROR] GetIssueByReporter: %s", err)
			reportedIssues = []model.Issue{}
		}
		comments, err := service.db.GetCommentsByUser(userName, 0, maxUserComments+1)
		if err != nil {
			log.Printf("[ERROR] GetCommentsByUser: %s", err)
			comments = []model.Comment{}
		}
		moreComments := false
		if len(comments) > maxUserComments {
			comments = comments[:maxUserComments]
			moreComments = true
		}
		if len(assignedIssues) == 0 && len(reportedIssues) == 0 && len(comments) == 0 {
			render(w, "pages/user_not_found", map[string]any{})
			return
		}
		avatarSet := make(map[string]struct{})
		for _, issue := range assignedIssues {
			avatarSet[issue.AssigneeAvatar] = struct{}{}
		}
		for _, issue := range reportedIssues {
			avatarSet[issue.ReporterAvatar] = struct{}{}
		}
		for _, comment := range comments {
			avatarSet[comment.AuthorAvatar] = struct{}{}
		}
		delete(avatarSet, "")
		render(w, "pages/user", map[string]any{
			"UserName":        userName,
			"UserAvatars":     slices.Collect(maps.Keys(avatarSet)),
			"MultipleAvatars": len(avatarSet) > 1,
			"AssignedIssues":  assignedIssues,
			"ReportedIssues":  reportedIssues,
			"Comments":        comments,
			"MoreComments":    moreComments,
			"NextComments":    maxUserComments,
		})
	}
}

func htmxUserCommentsHandler(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userName := r.PathValue("name")
		offset, err := strconv.Atoi(r.URL.Query().Get("offset"))
		if err != nil {
			offset = 0
		}
		comments, err := service.db.GetCommentsByUser(userName, offset, maxUserComments+1)
		fmt.Println(offset, maxUserComments, len(comments), err)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		moreComments := false
		if len(comments) > maxUserComments {
			comments = comments[:maxUserComments]
			moreComments = true
		}
		render(w, "partials/user_comments.html", map[string]any{
			"UserName":     userName,
			"Comments":     comments,
			"MoreComments": moreComments,
			"NextComments": offset + maxUserComments,
		})
	}
}

func queueOverviewHandler(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		queue, count, err := service.db.GetQueue(ctx)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		render(w, "pages/queue", map[string]any{
			"Queue": queue,
			"Count": count,
		})
	}
}

func htmxSearchHandler(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		search := r.Form.Get("search")
		if len(search) == 0 {
			w.Write([]byte(""))
			return
		}
		t0 := time.Now()
		issues, err := service.db.SearchIssues(search, 10)
		t1 := time.Now()
		if t1.Sub(t0) > time.Duration(4)*time.Second {
			log.Printf("[WARNING] Slow search! %s: search=%s", t1.Sub(t0), search)
		}
		if err != nil {
			log.Printf("[ERROR] Failed searching for '%s': %s", search, err.Error())
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		render(w, "partials/search_results", map[string]any{
			"Issues": issues,
		})
	}
}

func htmxRefreshHandler(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		issue, err := service.RefreshIssue(r.Context(), key)
		if err != nil {
			if errors.Is(err, model.ErrIssueRemoved) {
				render(w, "pages/issue_removed", map[string]any{
					"Key": key,
				})
				return
			}
			log.Printf("Failed refreshing %s: %s", key, err.Error())
			render(w, "partials/sync_failed", map[string]any{
				"SyncedDate": issue.SyncedDate,
			})
			return
		}
		if issue == nil {
			return
		}
		render(w, "pages/issue", map[string]any{
			"Issue":     issue,
			"IsRefresh": true,
		})
	}
}

func apiDocsHandler(w http.ResponseWriter, r *http.Request) {
	render(w, "pages/api_docs", map[string]string{"ActiveProject": ""})
}

func apiOpenApiHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/yaml; charset=utf-8")
	if _, err := w.Write(openAPISpec); err != nil {
		log.Printf("[ERROR] Failed to write OpenAPI specification: %s", err)
	}
}

func apiField(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

type V1IssueSummary struct {
	Key                string     `json:"key"`
	Summary            string     `json:"summary"`
	Status             *string    `json:"status"`
	Resolution         string     `json:"resolution"`
	ConfirmationStatus string     `json:"confirmation_status"`
	ReporterName       *string    `json:"reporter_name"`
	ReporterAvatar     *string    `json:"reporter_avatar"`
	AssigneeName       *string    `json:"assignee_name"`
	AssigneeAvatar     *string    `json:"assignee_avatar"`
	CreatedDate        *time.Time `json:"created_date"`
	UpdatedDate        *time.Time `json:"updated_date"`
	ResolvedDate       *time.Time `json:"resolved_date"`
	Votes              int        `json:"votes"`
}

type V1Issues struct {
	TotalCount int              `json:"total_count"`
	Issues     []V1IssueSummary `json:"issues"`
}

func newV1Issues(issues *[]model.Issue, totalCount int) V1Issues {
	results := make([]V1IssueSummary, 0, len(*issues))
	for i := range *issues {
		issue := &(*issues)[i]
		confirmationStatus := "Unconfirmed"
		if issue.ConfirmationStatus != "" {
			confirmationStatus = issue.ConfirmationStatus
		}
		resolution := "Unresolved"
		if issue.Resolution != "" {
			resolution = issue.Resolution
		}
		results = append(results, V1IssueSummary{
			Key:                issue.Key,
			Summary:            issue.Summary,
			Status:             apiField(issue.Status),
			Resolution:         resolution,
			ConfirmationStatus: confirmationStatus,
			ReporterName:       apiField(issue.ReporterName),
			ReporterAvatar:     apiField(issue.ReporterAvatar),
			AssigneeName:       apiField(issue.AssigneeName),
			AssigneeAvatar:     apiField(issue.AssigneeAvatar),
			CreatedDate:        issue.CreatedDate,
			UpdatedDate:        issue.UpdatedDate,
			ResolvedDate:       issue.ResolvedDate,
			Votes:              issue.Votes + issue.LegacyVotes,
		})
	}
	return V1Issues{
		TotalCount: totalCount,
		Issues:     results,
	}
}

func apiV1Issues(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		filter := ParseIssueFilter(query)
		limit, err := strconv.Atoi(query.Get("limit"))
		if err != nil {
			limit = 10
		}
		limit = min(max(limit, 1), 100)
		page, err := strconv.Atoi(query.Get("page"))
		if err != nil {
			page = 1
		}
		page = max(page, 1)
		offset := (page - 1) * limit
		t0 := time.Now()
		issues, count, err := service.db.FilterIssues(filter, offset, limit)
		t1 := time.Now()
		if t1.Sub(t0) > time.Duration(4)*time.Second {
			log.Printf("[WARNING] Slow filter (API)! %s: project=%s status=%s confirmation=%s resolution=%s priority=%s sort=%s search=%s", t1.Sub(t0), filter.project, filter.status, filter.confirmation, filter.resolution, filter.priority, filter.sort, filter.search)
		}
		if err != nil {
			log.Printf("[ERROR] API /v1/issues: %s", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		result := newV1Issues(&issues, count)
		err = json.NewEncoder(w).Encode(result)
		if err != nil {
			log.Printf("[ERROR] API /v1/issues: %s", err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
	}
}

type V1Issue = struct {
	Key                string     `json:"key"`
	Summary            string     `json:"summary"`
	ReporterName       *string    `json:"reporter_name"`
	ReporterAvatar     *string    `json:"reporter_avatar"`
	AssigneeName       *string    `json:"assignee_name"`
	AssigneeAvatar     *string    `json:"assignee_avatar"`
	Description        *string    `json:"description"`
	Environment        *string    `json:"environment"`
	Labels             []string   `json:"labels"`
	CreatedDate        *time.Time `json:"created_date"`
	UpdatedDate        *time.Time `json:"updated_date"`
	ResolvedDate       *time.Time `json:"resolved_date"`
	Status             *string    `json:"status"`
	ConfirmationStatus string     `json:"confirmation_status"`
	Resolution         string     `json:"resolution"`
	AffectedVersions   []string   `json:"affected_versions"`
	FixVersions        []string   `json:"fix_versions"`
	Category           []string   `json:"category"`
	MojangPriority     *string    `json:"mojang_priority"`
	Area               *string    `json:"area"`
	Components         []string   `json:"components"`
	Platform           *string    `json:"platform"`
	OSVersion          *string    `json:"os_version"`
	RealmsPlatform     *string    `json:"realms_platform"`
	ADO                *string    `json:"ado"`
	Votes              int        `json:"votes"`
}

func newV1Issue(issue *model.Issue) V1Issue {
	confirmationStatus := "Unconfirmed"
	if issue.ConfirmationStatus != "" {
		confirmationStatus = issue.ConfirmationStatus
	}
	resolution := "Unresolved"
	if issue.Resolution != "" {
		resolution = issue.Resolution
	}
	category := []string{}
	if issue.Category != nil {
		category = issue.Category
	}
	components := []string{}
	for _, v := range issue.Components {
		if v != "" {
			components = append(components, v)
		}
	}
	return V1Issue{
		Key:                issue.Key,
		Summary:            issue.Summary,
		ReporterName:       apiField(issue.ReporterName),
		ReporterAvatar:     apiField(issue.ReporterAvatar),
		AssigneeName:       apiField(issue.AssigneeName),
		AssigneeAvatar:     apiField(issue.AssigneeAvatar),
		Description:        apiField(issue.Description),
		Environment:        apiField(issue.Environment),
		Labels:             issue.Labels,
		CreatedDate:        issue.CreatedDate,
		UpdatedDate:        issue.UpdatedDate,
		ResolvedDate:       issue.ResolvedDate,
		Status:             apiField(issue.Status),
		ConfirmationStatus: confirmationStatus,
		Resolution:         resolution,
		AffectedVersions:   issue.AffectedVersions,
		FixVersions:        issue.FixVersions,
		Category:           category,
		MojangPriority:     apiField(issue.MojangPriority),
		Area:               apiField(issue.Area),
		Components:         components,
		Platform:           apiField(issue.Platform),
		OSVersion:          apiField(issue.OSVersion),
		RealmsPlatform:     apiField(issue.RealmsPlatform),
		ADO:                apiField(issue.ADO),
		Votes:              issue.LegacyVotes + issue.Votes,
	}
}

func apiV1Issue(service *IssueService) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := r.PathValue("key")
		issue, err := service.GetIssue(r.Context(), key)
		if err != nil {
			if errors.Is(err, model.ErrIssueRemoved) || errors.Is(err, model.ErrIssueNotFound) {
				http.Error(w, "Issue not found", http.StatusNotFound)
				return
			}
			log.Printf("[ERROR] API /v1/issues/%s: %s", key, err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		result := newV1Issue(issue)
		err = json.NewEncoder(w).Encode(result)
		if err != nil {
			log.Printf("[ERROR] API /v1/issues/%s: %s", key, err)
			http.Error(w, "Internal server error", http.StatusInternalServerError)
			return
		}
	}
}

func metricsHandler(w http.ResponseWriter, r *http.Request) {
	auth := r.Header.Get("Authorization")
	metricsToken := os.Getenv("METRICS_TOKEN")
	if metricsToken == "" || auth != "Bearer "+metricsToken {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	promhttp.Handler().ServeHTTP(w, r)
}

func formatTime(t any) string {
	switch v := t.(type) {
	case nil:
		return ""
	case *time.Time:
		if v == nil {
			return ""
		}
		return v.UTC().Format(time.RFC3339)
	case time.Time:
		return v.UTC().Format(time.RFC3339)
	default:
		return ""
	}
}

func icon(name string) template.HTML {
	path := fmt.Sprintf("templates/icons/%s.svg", name)
	bytes, err := os.ReadFile(path)
	if err != nil {
		return template.HTML(fmt.Sprintf("<!-- icon '%s' not found -->", name))
	}
	return template.HTML(bytes)
}
