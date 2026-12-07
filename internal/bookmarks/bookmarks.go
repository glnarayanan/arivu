package bookmarks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/glnarayanan/arivu/internal/assets"
	"github.com/glnarayanan/arivu/internal/auth"
	"github.com/glnarayanan/arivu/internal/config"
	"github.com/glnarayanan/arivu/internal/ids"
	"github.com/glnarayanan/arivu/internal/jobs"
	"github.com/glnarayanan/arivu/internal/providers"
	"github.com/glnarayanan/arivu/internal/safefetch"
	"github.com/glnarayanan/arivu/internal/sanitize"
)

type Service struct {
	db            *sql.DB
	jobs          *jobs.Queue
	fetcher       *safefetch.Client
	fetchPage     func(context.Context, string) (safefetch.Result, error)
	fetchMedia    func(context.Context, string, int64) (safefetch.MediaResult, error)
	ai            func(context.Context) providers.GeminiClient
	embed         func(context.Context) providers.EmbeddingClient
	assets        *assets.Store
	browser       config.BrowserCaptureConfig
	artifactQuota int64
	artifactMu    sync.Mutex
	searchMu      sync.Mutex
	sourceMu      sync.Mutex
	enqueueCreate func(context.Context, *sql.Tx, string, string, string) (string, error)
}

func (s *Service) SetAssetStore(store *assets.Store)                 { s.assets = store }
func (s *Service) SetBrowserCapture(cfg config.BrowserCaptureConfig) { s.browser = cfg }
func (s *Service) SetArtifactQuota(bytes int64)                      { s.artifactQuota = bytes }

type CountsResult struct {
	Users       int
	Bookmarks   int
	Collections int
	Summaries   int
}

func New(db *sql.DB, jobs *jobs.Queue, fetcher *safefetch.Client, client providers.GeminiClient) *Service {
	s := &Service{db: db, jobs: jobs, fetcher: fetcher, ai: func(context.Context) providers.GeminiClient { return client }}
	if fetcher != nil {
		s.fetchPage = fetcher.Fetch
		s.fetchMedia = fetcher.FetchMedia
	}
	s.enqueueCreate = jobs.EnqueueWithIDTx
	return s
}

func (s *Service) SetAIProvider(fn func(context.Context) providers.GeminiClient) {
	if fn != nil {
		s.ai = fn
	}
}

func (s *Service) aiClient(ctx context.Context) providers.GeminiClient {
	if s.ai == nil {
		return providers.GeminiClient{}
	}
	return s.ai(ctx)
}

func (s *Service) Create(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		URL          string   `json:"url"`
		Title        string   `json:"title"`
		CollectionID string   `json:"collection_id"`
		Note         string   `json:"note"`
		Quote        string   `json:"quote"`
		Annotation   string   `json:"annotation"`
		Tags         []string `json:"tags"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.URL) == "" {
		writeError(w, http.StatusBadRequest, "URL is required")
		return
	}
	if err := safefetch.ValidateURL(body.URL); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	parsed, _ := url.Parse(body.URL)
	title := fallback(strings.TrimSpace(body.Title), parsed.Hostname())
	quote := fallback(body.Quote, body.Annotation)
	result, err := s.CreateBookmark(r.Context(), CreateBookmarkInput{UserID: user.ID, URL: body.URL, Title: title, Domain: parsed.Hostname(), CollectionID: body.CollectionID, Note: body.Note, Quote: quote, Tags: body.Tags})
	if errors.Is(err, ErrCollectionNotFound) {
		writeError(w, http.StatusNotFound, "Collection not found")
		return
	}
	if err != nil && strings.Contains(strings.ToLower(err.Error()), "unique") {
		writeError(w, http.StatusConflict, "Bookmark already exists")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Bookmark could not be saved")
		return
	}
	bm, _ := s.getBookmark(r.Context(), user.ID, result.BookmarkID)
	s.refreshSearchIndex(r.Context(), user.ID)
	writeJSON(w, http.StatusOK, map[string]any{"bookmark": bm, "job_id": result.JobID, "connections": []any{}, "connections_count": 0})
}

func (s *Service) Reprocess(w http.ResponseWriter, r *http.Request, user auth.User) {
	bookmarkID := r.PathValue("id")
	var rawURL string
	if err := s.db.QueryRowContext(r.Context(), `SELECT url FROM bookmarks WHERE id=? AND user_id=?`, bookmarkID, user.ID).Scan(&rawURL); err != nil {
		writeError(w, http.StatusNotFound, "Bookmark not found")
		return
	}
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not queue bookmark")
		return
	}
	defer tx.Rollback()
	var existingJobID string
	err = tx.QueryRowContext(r.Context(), `SELECT id FROM jobs WHERE user_id=? AND type='bookmark.process' AND status IN ('queued','leased') AND json_extract(payload_json,'$.bookmark_id')=? ORDER BY created_at LIMIT 1`, user.ID, bookmarkID).Scan(&existingJobID)
	if err == nil {
		writeJSON(w, http.StatusOK, map[string]any{"message": "Bookmark is already queued for reprocessing", "job_id": existingJobID})
		return
	}
	if !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "Could not check bookmark queue")
		return
	}
	now := nowString()
	var retryOf string
	_ = tx.QueryRowContext(r.Context(), `SELECT id FROM capture_attempts WHERE bookmark_id=? AND user_id=? ORDER BY queued_at DESC LIMIT 1`, bookmarkID, user.ID).Scan(&retryOf)
	attemptID := ids.New()
	_, err = tx.ExecContext(r.Context(), `INSERT INTO capture_attempts(id,bookmark_id,user_id,retry_of_id,status,requested_url,engine,engine_version,queued_at) VALUES(?,?,?,NULLIF(?,''),'queued',?,'direct_http',?,?)`, attemptID, bookmarkID, user.ID, retryOf, rawURL, safefetch.ExtractorVersion, now)
	if err != nil {
		writeError(w, 500, "Could not queue bookmark")
		return
	}
	_, err = tx.ExecContext(r.Context(), `INSERT INTO ai_summaries(id,bookmark_id,user_id,processing_status,created_at,updated_at) VALUES(?,?,?,?,?,?) ON CONFLICT(bookmark_id) DO UPDATE SET processing_status='pending',updated_at=excluded.updated_at`, ids.New(), bookmarkID, user.ID, "pending", now, now)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not reset bookmark processing")
		return
	}
	jobID, err := s.jobs.EnqueueWithIDTx(r.Context(), tx, user.ID, "bookmark.process", bookmarkProcessPayload(bookmarkID, rawURL, "", attemptID))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not queue bookmark")
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not queue bookmark")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "Bookmark queued for reprocessing", "job_id": jobID})
}

// CreateExtensionAnnotation captures a selected external passage against an
// existing bookmark, or creates the bookmark and its first annotation together.
func (s *Service) CreateExtensionAnnotation(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		URL   string `json:"url"`
		Title string `json:"title"`
		Quote string `json:"quote"`
		Note  string `json:"note"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	body.URL = strings.TrimSpace(body.URL)
	body.Quote = strings.TrimSpace(body.Quote)
	body.Note = strings.TrimSpace(body.Note)
	if body.URL == "" {
		writeError(w, http.StatusBadRequest, "URL is required")
		return
	}
	if body.Quote == "" {
		writeError(w, http.StatusBadRequest, "Quote is required")
		return
	}
	if len(body.Quote) > maxAnnotationLen || len(body.Note) > maxAnnotationLen {
		writeError(w, http.StatusBadRequest, "Annotation is too large")
		return
	}
	if err := safefetch.ValidateURL(body.URL); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	parsed, _ := url.Parse(body.URL)
	now := time.Now().UTC().Format(time.RFC3339)
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not save annotation")
		return
	}
	defer tx.Rollback()

	var bookmarkID string
	err = tx.QueryRowContext(r.Context(), `SELECT id FROM bookmarks WHERE user_id=? AND url=?`, user.ID, body.URL).Scan(&bookmarkID)
	createdBookmark := false
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeError(w, http.StatusInternalServerError, "Could not save annotation")
		return
	}
	if errors.Is(err, sql.ErrNoRows) {
		bookmarkID = ids.New()
		result, insertErr := tx.ExecContext(r.Context(), `INSERT OR IGNORE INTO bookmarks(id,user_id,url,title,domain,created_at,updated_at) VALUES(?,?,?,?,?,?,?)`, bookmarkID, user.ID, body.URL, fallback(strings.TrimSpace(body.Title), parsed.Hostname()), parsed.Hostname(), now, now)
		if insertErr != nil {
			writeError(w, http.StatusInternalServerError, "Could not save annotation")
			return
		}
		rows, _ := result.RowsAffected()
		createdBookmark = rows > 0
		if !createdBookmark {
			if err := tx.QueryRowContext(r.Context(), `SELECT id FROM bookmarks WHERE user_id=? AND url=?`, user.ID, body.URL).Scan(&bookmarkID); err != nil {
				writeError(w, http.StatusInternalServerError, "Could not save annotation")
				return
			}
		} else {
			if _, err := tx.ExecContext(r.Context(), `INSERT INTO ai_summaries(id,bookmark_id,user_id,processing_status,created_at,updated_at) VALUES(?,?,?,?,?,?)`, ids.New(), bookmarkID, user.ID, "pending", now, now); err != nil {
				writeError(w, http.StatusInternalServerError, "Could not save annotation")
				return
			}
		}
	}

	annotationID := ids.New()
	if _, err := tx.ExecContext(r.Context(), `INSERT INTO annotations(id,user_id,bookmark_id,quote,note,selector_json,tags_json,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?)`, annotationID, user.ID, bookmarkID, body.Quote, body.Note, "{}", "[]", now, now); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not save annotation")
		return
	}
	jobID := ""
	if createdBookmark {
		jobID, err = s.enqueueCreate(r.Context(), tx, user.ID, "bookmark.process", bookmarkProcessPayload(bookmarkID, body.URL, ""))
		if err != nil {
			writeError(w, http.StatusInternalServerError, "Could not queue bookmark")
			return
		}
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not save annotation")
		return
	}

	bookmark, _ := s.getBookmark(r.Context(), user.ID, bookmarkID)
	annotation, _ := s.annotation(r.Context(), user.ID, annotationID)
	s.refreshSearchIndex(r.Context(), user.ID)
	writeJSON(w, http.StatusOK, map[string]any{"bookmark": bookmark, "annotation": annotation, "created_bookmark": createdBookmark, "job_id": jobID})
}

func (s *Service) Preview(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		URL string `json:"url"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	result, err := s.fetcher.Fetch(r.Context(), body.URL)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"url":          result.URL,
		"title":        fallback(result.Title, result.Domain),
		"description":  result.Description,
		"domain":       result.Domain,
		"favicon":      nil,
		"thumbnail":    nil,
		"reading_time": readingTime(result.Text),
	})
}

func (s *Service) List(w http.ResponseWriter, r *http.Request, user auth.User) {
	where, args := s.bookmarkFilter(r, user.ID)
	rows, err := s.db.QueryContext(r.Context(), `SELECT b.id,b.url,b.title,b.description,b.domain,b.favicon,b.thumbnail,b.reading_time,b.read_status,b.source,b.created_at,b.updated_at,b.last_accessed,b.view_count,b.version,b.sanitized_html,b.text_content FROM bookmarks b `+where+` ORDER BY b.created_at DESC LIMIT 200`, args...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not list bookmarks")
		return
	}
	defer rows.Close()
	result := []map[string]any{}
	for rows.Next() {
		result = append(result, scanBookmarkRow(rows))
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Service) bookmarkFilter(r *http.Request, userID string) (string, []any) {
	query := r.URL.Query()
	search := strings.TrimSpace(query.Get("search"))
	args := []any{userID}
	where := "WHERE b.user_id=?"
	if domain := strings.TrimSpace(query.Get("domain")); domain != "" {
		where += " AND b.domain=?"
		args = append(args, domain)
	}
	if source := strings.TrimSpace(query.Get("source")); source != "" {
		where += " AND b.source=?"
		args = append(args, source)
	}
	if status := query.Get("read_status"); status == "read" || status == "unread" {
		where += " AND b.read_status=?"
		args = append(args, status == "read")
	}
	if from := strings.TrimSpace(query.Get("date_from")); from != "" {
		where += " AND b.created_at>=?"
		args = append(args, from)
	}
	if to := strings.TrimSpace(query.Get("date_to")); to != "" {
		where += " AND b.created_at<=?"
		args = append(args, to)
	}
	if tag := tagSlug(query.Get("tag")); tag != "" {
		where += ` AND EXISTS (
			SELECT 1 FROM bookmark_tags bt
			JOIN tags t ON t.id=bt.tag_id AND t.user_id=bt.user_id
			LEFT JOIN tag_aliases ta ON ta.tag_id=t.id AND ta.user_id=t.user_id
			WHERE bt.bookmark_id=b.id AND bt.user_id=b.user_id AND (t.slug=? OR ta.alias_slug=?)
		)`
		args = append(args, tag, tag)
	}
	if search != "" {
		where += ` AND (
			b.title LIKE ? OR b.description LIKE ? OR b.text_content LIKE ?
			OR EXISTS (SELECT 1 FROM annotations a WHERE a.bookmark_id=b.id AND a.user_id=b.user_id AND (a.quote LIKE ? OR a.note LIKE ?))
			OR EXISTS (
				SELECT 1 FROM bookmark_notes bn
				JOIN notes n ON n.id=bn.note_id AND n.user_id=bn.user_id
				WHERE bn.bookmark_id=b.id AND bn.user_id=b.user_id AND (n.title LIKE ? OR n.body LIKE ?)
			)
		)`
		like := "%" + search + "%"
		args = append(args, like, like, like, like, like, like, like)
	}
	return where, args
}

func (s *Service) Get(w http.ResponseWriter, r *http.Request, user auth.User) {
	bm, err := s.getBookmark(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "Bookmark not found")
		return
	}
	summary := s.summary(r.Context(), user.ID, r.PathValue("id"))
	bm["ai_summary"] = summary
	bm["tags"] = s.bookmarkTags(r.Context(), user.ID, r.PathValue("id"))
	bm["annotations"] = s.bookmarkAnnotations(r.Context(), user.ID, r.PathValue("id"))
	bm["notes"] = s.bookmarkNotes(r.Context(), user.ID, r.PathValue("id"))
	bm["links"] = s.itemLinks(r.Context(), user.ID, "bookmark", r.PathValue("id"))
	bm["capture_attempts"] = s.captureAttempts(r.Context(), user.ID, r.PathValue("id"))
	bm["artifacts"] = s.bookmarkArtifacts(r.Context(), user.ID, r.PathValue("id"))
	evidence, evidenceErr := s.Evidence(r.Context(), user.ID, r.PathValue("id"))
	if evidenceErr != nil {
		writeError(w, http.StatusInternalServerError, "Could not load bookmark evidence")
		return
	}
	bm["evidence"] = evidencePayload(evidence)
	bm["capture_status"] = s.captureStatus(r.Context(), user.ID, r.PathValue("id"))
	writeJSON(w, http.StatusOK, bm)
}

func evidencePayload(items []BookmarkEvidence) []map[string]any {
	result := make([]map[string]any, 0, len(items))
	for _, item := range items {
		result = append(result, map[string]any{
			"id": item.ID, "kind": item.Kind, "origin": item.Origin,
			"authority": item.Authority, "canonical_url": item.CanonicalURL,
			"publisher_key": item.PublisherKey, "published_at": item.PublishedAt,
			"extraction_method": item.ExtractionMethod, "quality_status": item.QualityStatus,
			"quality_score":   item.QualityScore,
			"quality_reasons": item.QualityReasons, "extractor_version": item.ExtractorVersion,
			"selected": item.Selected, "preview": truncateText(item.Text, 800),
		})
	}
	return result
}

func (s *Service) ReadingProgress(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		Progress float64 `json:"progress"`
	}
	if decodeJSON(r, &body) != nil || body.Progress < 0 || body.Progress > 1 {
		writeError(w, http.StatusBadRequest, "progress must be between 0 and 1")
		return
	}
	result, err := s.db.ExecContext(r.Context(), `UPDATE bookmarks SET reading_progress=?,updated_at=? WHERE id=? AND user_id=?`, body.Progress, nowString(), r.PathValue("id"), user.ID)
	if err != nil {
		writeError(w, 500, "Could not save reading progress")
		return
	}
	if n, _ := result.RowsAffected(); n == 0 {
		writeError(w, 404, "Bookmark not found")
		return
	}
	writeJSON(w, 200, map[string]any{"reading_progress": body.Progress})
}

func (s *Service) Delete(w http.ResponseWriter, r *http.Request, user auth.User) {
	deleted, err := s.DeleteItemCommand(r.Context(), user.ID, "bookmark", r.PathValue("id"))
	if err != nil {
		writeError(w, 500, "Could not delete bookmark")
		return
	}
	if !deleted {
		writeError(w, http.StatusNotFound, "Bookmark not found")
		return
	}
	s.refreshSearchIndex(r.Context(), user.ID)
	writeJSON(w, http.StatusOK, map[string]any{"message": "Bookmark deleted"})
}

func (s *Service) ReadStatus(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		ReadStatus bool `json:"read_status"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	_, _ = s.db.ExecContext(r.Context(), `UPDATE bookmarks SET read_status=?, updated_at=? WHERE id=? AND user_id=?`, body.ReadStatus, time.Now().UTC().Format(time.RFC3339), r.PathValue("id"), user.ID)
	writeJSON(w, http.StatusOK, map[string]any{"read_status": body.ReadStatus})
}

func (s *Service) Accessed(w http.ResponseWriter, r *http.Request, user auth.User) {
	now := time.Now().UTC().Format(time.RFC3339)
	_, _ = s.db.ExecContext(r.Context(), `UPDATE bookmarks SET last_accessed=?, view_count=view_count+1 WHERE id=? AND user_id=?`, now, r.PathValue("id"), user.ID)
	_, _ = s.db.ExecContext(r.Context(), `INSERT INTO bookmark_accesses(id,bookmark_id,user_id,accessed_at,context) VALUES(?,?,?,?,?)`, ids.New(), r.PathValue("id"), user.ID, now, "web")
	writeJSON(w, http.StatusOK, map[string]any{"last_accessed": now})
}

func (s *Service) Search(w http.ResponseWriter, r *http.Request, user auth.User) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		q = strings.TrimSpace(r.URL.Query().Get("query"))
	}
	if len(q) < 2 {
		writeJSON(w, http.StatusOK, map[string]any{"results": []any{}})
		return
	}
	req := r.Clone(r.Context())
	values := req.URL.Query()
	values.Set("search", q)
	req.URL.RawQuery = values.Encode()
	s.List(w, req, user)
}

func (s *Service) SearchAnswer(w http.ResponseWriter, r *http.Request, user auth.User) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		q = strings.TrimSpace(r.URL.Query().Get("query"))
	}
	if len(q) < 2 || len(q) > maxSearchLen {
		writeError(w, http.StatusBadRequest, "query must be between 2 and 2000 characters")
		return
	}
	results, _, err := s.searchIndex(r.Context(), user.ID, q, r.URL.Query(), 8)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not answer search")
		return
	}
	type citation struct {
		ID             string   `json:"id"`
		Type           string   `json:"type"`
		Title          string   `json:"title"`
		URL            string   `json:"url"`
		Domain         string   `json:"domain"`
		Snippet        string   `json:"snippet"`
		WhyShown       []string `json:"why_shown"`
		FreshnessScore float64  `json:"freshness_score"`
		FeedbackState  string   `json:"feedback_state"`
	}
	var citations []citation
	for _, result := range results {
		itemType := stringValue(result["item_type"])
		id := stringValue(result["item_id"])
		title := stringValue(result["title"])
		source := stringValue(result["source"])
		snippet := stringValue(result["snippet"])
		cite := citation{ID: id, Type: itemType, Title: title, Domain: source, Snippet: snippet, WhyShown: stringSlice(result["why_shown"]), FreshnessScore: numberValue(result["freshness_score"]), FeedbackState: s.feedbackState(r.Context(), user.ID, itemType, id, "answer")}
		if itemType == "bookmark" {
			_ = s.db.QueryRowContext(r.Context(), `SELECT url,domain FROM bookmarks WHERE id=? AND user_id=?`, id, user.ID).Scan(&cite.URL, &cite.Domain)
		}
		citations = append(citations, cite)
	}
	if len(citations) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"answer": "No saved items matched this query.", "citations": []any{}})
		return
	}
	seenAnswerParts := map[string]struct{}{}
	var answerParts []string
	for _, citation := range citations {
		if len(answerParts) >= 8 {
			break
		}
		if citation.Type == "bookmark" {
			summary := s.summary(r.Context(), user.ID, citation.ID)
			appendAnswerPart(&answerParts, seenAnswerParts, summary["one_sentence"], 8)
			appendAnswerPart(&answerParts, seenAnswerParts, summary["highlights"], 8)
			appendAnswerPart(&answerParts, seenAnswerParts, summary["bullet_points"], 8)
		}
		appendAnswerPart(&answerParts, seenAnswerParts, citation.Snippet, 8)
	}
	answer := "Found " + fmt.Sprint(len(citations)) + " saved item"
	if len(citations) != 1 {
		answer += "s"
	}
	if len(answerParts) > 0 {
		answer = "Answer from your saved context: " + strings.Join(answerParts, " ")
	} else {
		answer += " that mention this query. Use the citations below to inspect the original saved context."
	}
	writeJSON(w, http.StatusOK, map[string]any{"answer": answer, "citations": citations})
}

func (s *Service) Related(w http.ResponseWriter, r *http.Request, user auth.User) {
	limit := queryInt(r, "limit", 5, 1, 50)
	source, err := s.graphBookmark(r.Context(), user.ID, r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "Bookmark not found")
		return
	}
	status := s.semanticStatus(r.Context(), user.ID, s.embedder(r.Context()))
	if len(source.Embedding) == 0 {
		message := "Semantic analysis not yet available for this bookmark"
		if status == SemanticNotConfigured {
			message = semanticStatusMessage(status)
		}
		writeJSON(w, http.StatusOK, map[string]any{"related": []any{}, "message": message, "semantic_status": status})
		return
	}
	bookmarks, err := s.graphBookmarks(r.Context(), user.ID, 500, true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load related bookmarks")
		return
	}
	related := []map[string]any{}
	for _, bookmark := range bookmarks {
		if bookmark.ID == source.ID || len(bookmark.Embedding) == 0 {
			continue
		}
		similarity := cosineSimilarity(source.Embedding, bookmark.Embedding)
		if similarity < 0.3 {
			continue
		}
		payload := cloneMap(bookmark.Data)
		payload["entities"] = bookmark.Entities
		payload["concepts"] = bookmark.Concepts
		payload["similarity_score"] = roundFloat(similarity, 4)
		related = append(related, payload)
	}
	sort.SliceStable(related, func(i, j int) bool {
		return numberValue(related[i]["similarity_score"]) > numberValue(related[j]["similarity_score"])
	})
	if len(related) > limit {
		related = related[:limit]
	}
	writeJSON(w, http.StatusOK, map[string]any{"related": related, "semantic_status": status})
}

func (s *Service) Collections(w http.ResponseWriter, r *http.Request, user auth.User) {
	rows, err := s.db.QueryContext(r.Context(), `SELECT id,name,description,color,created_at,updated_at,parent_id,sibling_order FROM collections WHERE user_id=? ORDER BY COALESCE(parent_id,''),sibling_order,name COLLATE NOCASE`, user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load collections")
		return
	}
	defer rows.Close()
	var result []map[string]any
	for rows.Next() {
		var id, name, description, color, created, updated, parent sql.NullString
		var order int
		if err := rows.Scan(&id, &name, &description, &color, &created, &updated, &parent, &order); err != nil {
			log.Printf("collection row skipped: %v", err)
			continue
		}
		result = append(result, map[string]any{"id": id.String, "name": name.String, "description": description.String, "color": color.String, "parent_id": nullString(parent), "sibling_order": order, "created_at": created.String, "updated_at": updated.String})
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Service) CreateCollection(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		Name         string `json:"name"`
		Description  string `json:"description"`
		Color        string `json:"color"`
		ParentID     string `json:"parent_id"`
		SiblingOrder int    `json:"sibling_order"`
	}
	if err := decodeJSON(r, &body); err != nil || strings.TrimSpace(body.Name) == "" {
		writeError(w, http.StatusBadRequest, "Name is required")
		return
	}
	now := time.Now().UTC().Format(time.RFC3339)
	id := ids.New()
	if body.ParentID != "" && !s.ownsCollection(r.Context(), user.ID, body.ParentID) {
		writeError(w, http.StatusNotFound, "Parent collection not found")
		return
	}
	_, err := s.db.ExecContext(r.Context(), `INSERT INTO collections(id,user_id,parent_id,sibling_order,name,description,color,created_at,updated_at) VALUES(?,?,NULLIF(?,''),?,?,?,?,?,?)`, id, user.ID, body.ParentID, body.SiblingOrder, strings.TrimSpace(body.Name), body.Description, body.Color, now, now)
	if err != nil {
		writeError(w, http.StatusConflict, "Collection already exists")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id, "name": body.Name, "parent_id": nullableExportString(body.ParentID), "sibling_order": body.SiblingOrder, "description": body.Description, "color": body.Color, "created_at": now, "updated_at": now})
}

// UpdateCollection renames, reorders, or moves a collection. Traversal is capped
// to protect corrupt/imported databases from unbounded recursive work.
func (s *Service) UpdateCollection(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		Name         *string `json:"name"`
		ParentID     *string `json:"parent_id"`
		SiblingOrder *int    `json:"sibling_order"`
	}
	if decodeJSON(r, &body) != nil || !s.ownsCollection(r.Context(), user.ID, r.PathValue("id")) {
		writeError(w, 404, "Collection not found")
		return
	}
	if body.Name != nil && strings.TrimSpace(*body.Name) == "" {
		writeError(w, 400, "Name is required")
		return
	}
	parent := ""
	_ = s.db.QueryRowContext(r.Context(), `SELECT COALESCE(parent_id,'') FROM collections WHERE id=? AND user_id=?`, r.PathValue("id"), user.ID).Scan(&parent)
	if body.ParentID != nil {
		parent = strings.TrimSpace(*body.ParentID)
	}
	if parent != "" && !s.ownsCollection(r.Context(), user.ID, parent) {
		writeError(w, 404, "Parent collection not found")
		return
	}
	if parent == r.PathValue("id") || s.collectionDescendant(r.Context(), user.ID, r.PathValue("id"), parent) {
		writeError(w, 409, "Move would create a cycle")
		return
	}
	name := ""
	order := 0
	_ = s.db.QueryRowContext(r.Context(), `SELECT name,sibling_order FROM collections WHERE id=? AND user_id=?`, r.PathValue("id"), user.ID).Scan(&name, &order)
	if body.Name != nil {
		name = strings.TrimSpace(*body.Name)
	}
	if body.SiblingOrder != nil {
		order = *body.SiblingOrder
	}
	if _, err := s.db.ExecContext(r.Context(), `UPDATE collections SET name=?,parent_id=NULLIF(?,''),sibling_order=?,updated_at=? WHERE id=? AND user_id=?`, name, parent, order, nowString(), r.PathValue("id"), user.ID); err != nil {
		writeError(w, 409, "Collection name already exists")
		return
	}
	writeJSON(w, 200, map[string]any{"id": r.PathValue("id"), "name": name, "parent_id": nullableExportString(parent), "sibling_order": order})
}

func (s *Service) collectionDescendant(ctx context.Context, userID, ancestor, candidate string) bool {
	for depth := 0; candidate != "" && depth < 100; depth++ {
		if candidate == ancestor {
			return true
		}
		var next string
		if s.db.QueryRowContext(ctx, `SELECT COALESCE(parent_id,'') FROM collections WHERE id=? AND user_id=?`, candidate, userID).Scan(&next) != nil {
			return false
		}
		candidate = next
	}
	return candidate != ""
}

// DeleteCollection is deliberately non-recursive. Children must be moved or
// deleted first; bookmark records are never deleted (only memberships cascade).
func (s *Service) DeleteCollection(w http.ResponseWriter, r *http.Request, user auth.User) {
	var children int
	_ = s.db.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM collections WHERE parent_id=? AND user_id=?`, r.PathValue("id"), user.ID).Scan(&children)
	if children > 0 {
		writeError(w, 409, "Collection has child collections; move or delete them first")
		return
	}
	res, err := s.db.ExecContext(r.Context(), `DELETE FROM collections WHERE id=? AND user_id=?`, r.PathValue("id"), user.ID)
	if err != nil {
		writeError(w, 500, "Could not delete collection")
		return
	}
	if n, _ := res.RowsAffected(); n == 0 {
		writeError(w, 404, "Collection not found")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) AddToCollection(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		BookmarkID string `json:"bookmark_id"`
	}
	if err := decodeJSON(r, &body); err != nil || body.BookmarkID == "" {
		writeError(w, http.StatusBadRequest, "bookmark_id is required")
		return
	}
	if !s.ownsCollection(r.Context(), user.ID, r.PathValue("id")) || !s.ownsBookmark(r.Context(), user.ID, body.BookmarkID) {
		writeError(w, http.StatusNotFound, "Collection or bookmark not found")
		return
	}
	_, err := s.db.ExecContext(r.Context(), `INSERT OR IGNORE INTO collection_bookmarks(collection_id,bookmark_id,user_id,added_at) VALUES(?,?,?,?)`, r.PathValue("id"), body.BookmarkID, user.ID, time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		writeError(w, http.StatusBadRequest, "Could not add bookmark to collection")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "Bookmark added"})
}

func (s *Service) ownsCollection(ctx context.Context, userID, collectionID string) bool {
	var found string
	return s.db.QueryRowContext(ctx, `SELECT id FROM collections WHERE id=? AND user_id=?`, collectionID, userID).Scan(&found) == nil
}

func (s *Service) ownsBookmark(ctx context.Context, userID, bookmarkID string) bool {
	var found string
	return s.db.QueryRowContext(ctx, `SELECT id FROM bookmarks WHERE id=? AND user_id=?`, bookmarkID, userID).Scan(&found) == nil
}

func (s *Service) AnalyticsSummary(w http.ResponseWriter, r *http.Request, user auth.User) {
	writeJSON(w, http.StatusOK, map[string]any{
		"stats":    s.analyticsStats(r.Context(), user.ID),
		"topics":   s.analyticsTopics(r.Context(), user.ID),
		"patterns": s.analyticsPatterns(r.Context(), user.ID),
		"insights": s.localInsights(r.Context(), user.ID),
	})
}

func (s *Service) AnalyticsTopics(w http.ResponseWriter, r *http.Request, user auth.User) {
	writeJSON(w, http.StatusOK, map[string]any{"topics": s.analyticsTopics(r.Context(), user.ID)})
}

func (s *Service) AnalyticsPatterns(w http.ResponseWriter, r *http.Request, user auth.User) {
	writeJSON(w, http.StatusOK, s.analyticsPatterns(r.Context(), user.ID))
}

func (s *Service) AnalyticsReadingStats(w http.ResponseWriter, r *http.Request, user auth.User) {
	writeJSON(w, http.StatusOK, s.analyticsStats(r.Context(), user.ID))
}

func (s *Service) AnalyticsInsights(w http.ResponseWriter, r *http.Request, user auth.User) {
	writeJSON(w, http.StatusOK, map[string]any{"insights": s.analyticsInsights(r.Context(), user.ID)})
}

func (s *Service) analyticsStats(ctx context.Context, userID string) map[string]any {
	var total, read, unread, collections, readingMinutes int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(SUM(CASE WHEN read_status THEN 1 ELSE 0 END),0), COALESCE(SUM(CASE WHEN read_status THEN 0 ELSE 1 END),0), COALESCE(SUM(reading_time),0) FROM bookmarks WHERE user_id=?`, userID).Scan(&total, &read, &unread, &readingMinutes)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM collections WHERE user_id=?`, userID).Scan(&collections)
	completion := 0.0
	if total > 0 {
		completion = float64(read) / float64(total) * 100
	}
	return map[string]any{
		"total_bookmarks":    total,
		"total_collections":  collections,
		"read_bookmarks":     read,
		"unread_bookmarks":   unread,
		"reading_minutes":    readingMinutes,
		"completion_percent": completion,
	}
}

func (s *Service) analyticsTopics(ctx context.Context, userID string) []map[string]any {
	rows, err := s.db.QueryContext(ctx, `SELECT domain,COUNT(*) AS c FROM bookmarks WHERE user_id=? AND domain<>'' GROUP BY domain ORDER BY c DESC LIMIT 20`, userID)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	var topics []map[string]any
	for rows.Next() {
		var domain string
		var count int
		if err := rows.Scan(&domain, &count); err != nil {
			log.Printf("analytics topic row skipped: %v", err)
			continue
		}
		topics = append(topics, map[string]any{"topic": domain, "count": count})
	}
	return topics
}

func (s *Service) analyticsPatterns(ctx context.Context, userID string) map[string]any {
	return map[string]any{"patterns": []map[string]any{{"label": "Saved bookmarks", "value": count(ctx, s.db, "bookmarks", userID)}}}
}

func (s *Service) analyticsInsights(ctx context.Context, userID string) []map[string]any {
	insights := s.localInsights(ctx, userID)
	insightCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if generated, err := s.aiClient(ctx).GenerateInsight(insightCtx, s.analyticsPrompt(ctx, userID)); err == nil && strings.TrimSpace(generated) != "" {
		insights = append(insights, map[string]any{"type": "ai", "message": strings.TrimSpace(generated), "severity": "info"})
	}
	return insights
}

func (s *Service) localInsights(ctx context.Context, userID string) []map[string]any {
	var total, unread, savedRecent, readRecent, readingMinutes int
	cutoff := time.Now().UTC().AddDate(0, 0, -30).Format(time.RFC3339)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN read_status=0 THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN created_at>=? THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN last_accessed>=? THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN last_accessed>=? THEN reading_time ELSE 0 END),0) FROM bookmarks WHERE user_id=?`, cutoff, cutoff, cutoff, userID).Scan(&total, &unread, &savedRecent, &readRecent, &readingMinutes)
	insights := []map[string]any{}
	completion := 0.0
	if savedRecent > 0 {
		completion = float64(readRecent) / float64(savedRecent) * 100
	}
	if savedRecent >= 5 && completion < 40 {
		insights = append(insights, map[string]any{"type": "completion", "message": fmt.Sprintf("You save more than you read: %.1f%% of recent bookmarks were revisited.", completion), "severity": "warning"})
	} else if savedRecent > 0 && completion >= 70 {
		insights = append(insights, map[string]any{"type": "completion", "message": fmt.Sprintf("Strong reading habit: %.1f%% of recent bookmarks were revisited.", completion), "severity": "success"})
	}
	if unread > 50 {
		insights = append(insights, map[string]any{"type": "backlog", "message": fmt.Sprintf("You have %d unread bookmarks. Consider reviewing your backlog.", unread), "severity": "warning"})
	} else if unread > 0 {
		insights = append(insights, map[string]any{"type": "backlog", "message": fmt.Sprintf("You have %d unread bookmarks waiting for review.", unread), "severity": "info"})
	}
	if readingMinutes >= 600 {
		insights = append(insights, map[string]any{"type": "reading_time", "message": fmt.Sprintf("You spent %.1f hours reading this month.", float64(readingMinutes)/60), "severity": "success"})
	} else if readingMinutes < 60 && savedRecent >= 10 {
		insights = append(insights, map[string]any{"type": "reading_time", "message": "You save bookmarks but spend little time reading. Try scheduling reading time.", "severity": "info"})
	}
	if len(insights) == 0 && total > 0 {
		insights = append(insights, map[string]any{"type": "library", "message": "Your library is ready for topic review and resurfacing.", "severity": "info"})
	}
	return insights
}

func (s *Service) analyticsPrompt(ctx context.Context, userID string) string {
	var total, unread, read, collections int
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*),COALESCE(SUM(CASE WHEN read_status=0 THEN 1 ELSE 0 END),0),COALESCE(SUM(CASE WHEN read_status=1 THEN 1 ELSE 0 END),0) FROM bookmarks WHERE user_id=?`, userID).Scan(&total, &unread, &read)
	_ = s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM collections WHERE user_id=?`, userID).Scan(&collections)
	return fmt.Sprintf("Write one concise, specific learning insight for an Arivu user. Stats: total bookmarks=%d, read=%d, unread=%d, collections=%d. Avoid generic advice and do not mention implementation details.", total, read, unread, collections)
}

func (s *Service) Resurfacing(w http.ResponseWriter, r *http.Request, user auth.User) {
	limit := queryInt(r, "limit", 5, 1, 50)
	candidates, err := s.resurfacingCandidates(r.Context(), user.ID, 500)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load resurfacing suggestions")
		return
	}
	var suggestions []map[string]any
	for i, candidate := range candidates {
		if i >= limit {
			break
		}
		suggestions = append(suggestions, candidate.Bookmark)
	}
	writeJSON(w, http.StatusOK, map[string]any{"suggestions": suggestions, "total_candidates": len(candidates)})
}

func (s *Service) SnoozeResurfacing(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		Days int `json:"days"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	if body.Days <= 0 {
		body.Days = 7
	}
	if body.Days > 90 {
		writeError(w, http.StatusBadRequest, "days must be between 1 and 90")
		return
	}
	if !s.bookmarkExists(r.Context(), user.ID, r.PathValue("id")) {
		writeError(w, http.StatusNotFound, "Bookmark not found")
		return
	}
	snoozeUntil := time.Now().UTC().AddDate(0, 0, body.Days).Format(time.RFC3339)
	_, _ = s.db.ExecContext(r.Context(), `UPDATE bookmarks SET resurfacing_snoozed_until=?, updated_at=? WHERE id=? AND user_id=?`, snoozeUntil, time.Now().UTC().Format(time.RFC3339), r.PathValue("id"), user.ID)
	writeJSON(w, http.StatusOK, map[string]any{"message": fmt.Sprintf("Bookmark snoozed for %d days", body.Days), "snoozed_until": snoozeUntil})
}

func (s *Service) ArchiveResurfacing(w http.ResponseWriter, r *http.Request, user auth.User) {
	s.setResurfacingArchived(w, r, user, true)
}

func (s *Service) UnarchiveResurfacing(w http.ResponseWriter, r *http.Request, user auth.User) {
	s.setResurfacingArchived(w, r, user, false)
}

func (s *Service) setResurfacingArchived(w http.ResponseWriter, r *http.Request, user auth.User, archived bool) {
	if !s.bookmarkExists(r.Context(), user.ID, r.PathValue("id")) {
		writeError(w, http.StatusNotFound, "Bookmark not found")
		return
	}
	_, _ = s.db.ExecContext(r.Context(), `UPDATE bookmarks SET resurfacing_archived=?, updated_at=? WHERE id=? AND user_id=?`, archived, time.Now().UTC().Format(time.RFC3339), r.PathValue("id"), user.ID)
	if archived {
		writeJSON(w, http.StatusOK, map[string]any{"message": "Bookmark archived from resurfacing"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "Bookmark unarchived from resurfacing"})
}

func (s *Service) MemoryJogger(w http.ResponseWriter, r *http.Request, user auth.User) {
	candidates, err := s.resurfacingCandidates(r.Context(), user.ID, 200)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load memory jogger")
		return
	}
	if len(candidates) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"bookmark": nil, "context": nil, "has_memory": false, "message": "Save more bookmarks to unlock daily memories"})
		return
	}
	top := candidates[0]
	writeJSON(w, http.StatusOK, map[string]any{
		"bookmark":   top.Bookmark,
		"has_memory": true,
		"context": map[string]any{
			"days_since_saved":    daysSinceString(top.Bookmark["created_at"]),
			"days_since_accessed": top.DaysSinceAccess,
			"connection_count":    0,
			"connected_topics":    []any{},
			"reason":              top.Bookmark["resurfacing_reason"],
		},
	})
}

func (s *Service) KnowledgeGraph(w http.ResponseWriter, r *http.Request, user auth.User) {
	limit := queryInt(r, "limit", 50, 1, 500)
	bookmarks, err := s.graphBookmarks(r.Context(), user.ID, limit, true)
	if err == nil && len(bookmarks) == 0 {
		// Without current vectors the graph still shows entities and
		// concepts; similarity links return once items are embedded.
		bookmarks, err = s.graphBookmarksFor(r.Context(), user.ID, limit, graphSemanticBookmarks)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not load knowledge graph")
		return
	}
	payload := s.graphPayload(bookmarks)
	status := s.semanticStatus(r.Context(), user.ID, s.embedder(r.Context()))
	payload["semantic_status"] = status
	if message := semanticStatusMessage(status); message != "" {
		payload["semantic_message"] = message
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Service) GraphSearch(w http.ResponseWriter, r *http.Request, user auth.User) {
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if query == "" {
		query = strings.TrimSpace(r.URL.Query().Get("q"))
	}
	if len(query) < 3 {
		writeError(w, http.StatusBadRequest, "Query must be at least 3 characters")
		return
	}
	if len(query) > 10240 {
		writeError(w, http.StatusBadRequest, "Query too large (max 10KB)")
		return
	}
	limit := queryInt(r, "limit", 10, 1, 50)
	client := s.embedder(r.Context())
	status := s.semanticStatus(r.Context(), user.ID, client)
	mode := "semantic"
	bookmarks, err := s.graphBookmarks(r.Context(), user.ID, 500, true)
	if err == nil && len(bookmarks) == 0 {
		// No vectors in the current space (embeddings unconfigured or being
		// rebuilt): rank the same eligible bookmarks by keywords and topics.
		mode = "keyword"
		bookmarks, err = s.graphBookmarksFor(r.Context(), user.ID, 500, graphSemanticBookmarks)
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not search knowledge graph")
		return
	}
	semanticMessage := semanticStatusMessage(status)
	if len(bookmarks) == 0 {
		writeJSON(w, http.StatusOK, map[string]any{"results": []any{}, "message": "No bookmarks with semantic data available", "semantic_status": status, "semantic_message": semanticMessage, "mode": mode})
		return
	}
	var queryEmbedding []float64
	if mode == "semantic" {
		if embedding, err := s.embedText(r.Context(), client, query); err == nil {
			queryEmbedding = embedding
		}
	}
	results, threshold := rankGraphSearch(query, queryEmbedding, bookmarks)
	if len(results) > limit {
		results = results[:limit]
	}
	var message any
	if len(results) == 0 {
		message = "No strongly matching bookmarks found. Try different search terms."
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results, "query": query, "adaptive_threshold": roundFloat(threshold, 4), "message": message, "semantic_status": status, "semantic_message": semanticMessage, "mode": mode})
}

func (s *Service) ExpandQuery(w http.ResponseWriter, r *http.Request, user auth.User) {
	query := strings.TrimSpace(r.URL.Query().Get("query"))
	if len(query) < 2 {
		writeError(w, http.StatusBadRequest, "Query must be at least 2 characters")
		return
	}
	if len(query) > 10240 {
		writeError(w, http.StatusBadRequest, "Query too large (max 10KB)")
		return
	}
	maxExpansions := queryInt(r, "max_expansions", 10, 1, 50)
	bookmarks, err := s.graphBookmarks(r.Context(), user.ID, 500, false)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not expand query")
		return
	}
	response := expandGraphQuery(query, maxExpansions, bookmarks)
	writeJSON(w, http.StatusOK, response)
}
func (s *Service) Aged(w http.ResponseWriter, r *http.Request, user auth.User) { s.List(w, r, user) }
func (s *Service) Duplicates(w http.ResponseWriter, r *http.Request, user auth.User) {
	bookmarks, err := s.duplicateCandidates(r.Context(), user.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not detect duplicates")
		return
	}
	groups := []map[string]any{}
	byURL := map[string][]duplicateBookmark{}
	for _, bookmark := range bookmarks {
		if bookmark.NormalizedURL != "" {
			byURL[bookmark.NormalizedURL] = append(byURL[bookmark.NormalizedURL], bookmark)
		}
	}
	for normalized, group := range byURL {
		if len(group) < 2 {
			continue
		}
		groups = append(groups, map[string]any{"type": "exact_url", "url": normalized, "count": len(group), "bookmarks": duplicatePayloads(group)})
	}
	seenSimilar := map[string]bool{}
	for i := range bookmarks {
		if len(bookmarks[i].Embedding) == 0 {
			continue
		}
		for j := i + 1; j < len(bookmarks); j++ {
			if len(bookmarks[j].Embedding) == 0 {
				continue
			}
			similarity := cosineSimilarityWithNorms(bookmarks[i].Embedding, bookmarks[j].Embedding, bookmarks[i].EmbeddingNorm, bookmarks[j].EmbeddingNorm)
			if similarity < 0.85 {
				continue
			}
			key := bookmarks[i].Data["id"].(string) + ":" + bookmarks[j].Data["id"].(string)
			if seenSimilar[key] {
				continue
			}
			seenSimilar[key] = true
			groups = append(groups, map[string]any{"type": "similar_content", "similarity": similarity, "bookmarks": []map[string]any{bookmarks[i].Data, bookmarks[j].Data}})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"duplicates": groups, "semantic_status": s.semanticStatus(r.Context(), user.ID, s.embedder(r.Context()))})
}
func (s *Service) Merge(w http.ResponseWriter, r *http.Request, user auth.User) {
	bookmarkIDs, err := decodeMergeIDs(r)
	if err != nil || len(bookmarkIDs) < 2 {
		writeError(w, http.StatusBadRequest, "Need at least 2 bookmarks to merge")
		return
	}
	s.searchMu.Lock()
	defer s.searchMu.Unlock()
	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not merge bookmarks")
		return
	}
	defer tx.Rollback()
	owned, err := ownedBookmarkIDs(r.Context(), tx, user.ID, bookmarkIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not merge bookmarks")
		return
	}
	if len(owned) < 2 {
		writeError(w, http.StatusNotFound, "Bookmarks not found")
		return
	}
	keepID := owned[0]
	deleteIDs := owned[1:]
	var ftsTableCount int
	if err := tx.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='search_fts'`).Scan(&ftsTableCount); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not merge bookmarks")
		return
	}
	if err := mergeBookmarkRows(r.Context(), tx, user.ID, keepID, deleteIDs, ftsTableCount > 0); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not merge bookmarks")
		return
	}
	if err := tx.Commit(); err != nil {
		writeError(w, http.StatusInternalServerError, "Could not merge bookmarks")
		return
	}
	kept, _ := s.getBookmark(r.Context(), user.ID, keepID)
	if _, err := s.rebuildSearchIndexLocked(r.Context(), user.ID); err != nil {
		log.Printf("search projection rebuild failed after bookmark merge for user %s: %v", user.ID, err)
	}
	writeJSON(w, http.StatusOK, map[string]any{"message": "Bookmarks merged", "kept_bookmark": kept, "merged_count": len(deleteIDs)})
}
func (s *Service) BulkDelete(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		BookmarkIDs []string `json:"bookmark_ids"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	deleted, err := s.DeleteItemsCommand(r.Context(), user.ID, "bookmark", body.BookmarkIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Could not delete bookmarks")
		return
	}
	if deleted > 0 {
		s.refreshSearchIndex(r.Context(), user.ID)
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted_count": deleted})
}
func (s *Service) BulkMarkRead(w http.ResponseWriter, r *http.Request, user auth.User) {
	var body struct {
		BookmarkIDs []string `json:"bookmark_ids"`
		ReadStatus  bool     `json:"read_status"`
	}
	if err := decodeJSON(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid request")
		return
	}
	updated := 0
	for _, id := range body.BookmarkIDs {
		res, _ := s.db.ExecContext(r.Context(), `UPDATE bookmarks SET read_status=?, updated_at=? WHERE id=? AND user_id=?`, body.ReadStatus, time.Now().UTC().Format(time.RFC3339), id, user.ID)
		if n, _ := res.RowsAffected(); n > 0 {
			updated++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"updated_count": updated})
}

func (s *Service) Counts(ctx context.Context) CountsResult {
	return CountsResult{Users: count(ctx, s.db, "users", ""), Bookmarks: count(ctx, s.db, "bookmarks", ""), Collections: count(ctx, s.db, "collections", ""), Summaries: count(ctx, s.db, "ai_summaries", "")}
}

func (s *Service) getBookmark(ctx context.Context, userID, id string) (map[string]any, error) {
	row := s.db.QueryRowContext(ctx, `SELECT id,url,title,description,domain,favicon,thumbnail,reading_time,read_status,source,created_at,updated_at,last_accessed,view_count,version,sanitized_html,text_content FROM bookmarks WHERE id=? AND user_id=?`, id, userID)
	bm := scanBookmarkRow(row)
	if bm["id"] == "" {
		return nil, errors.New("not found")
	}
	var progress float64
	_ = s.db.QueryRowContext(ctx, `SELECT reading_progress FROM bookmarks WHERE id=? AND user_id=?`, id, userID).Scan(&progress)
	bm["reading_progress"] = progress
	return bm, nil
}

func (s *Service) summary(ctx context.Context, userID, bookmarkID string) map[string]any {
	return scanSummary(s.db.QueryRowContext(ctx, `SELECT one_sentence,bullet_points_json,long_form,highlights_json,suggested_tags_json,processing_status,provider,model,prompt_version,validator_version,evidence_hash,validation_status,validation_reasons_json,highlight_spans_json,generated_at FROM ai_summaries WHERE bookmark_id=? AND user_id=?`, bookmarkID, userID))
}

func scanSummary(row scanner, extra ...any) map[string]any {
	var one, bullets, long, highlights, tags, status, providerName, model, promptVersion, validatorVersion, evidenceHash, validationStatus, validationReasons, highlightSpans, generatedAt sql.NullString
	err := row.Scan(append([]any{&one, &bullets, &long, &highlights, &tags, &status, &providerName, &model, &promptVersion, &validatorVersion, &evidenceHash, &validationStatus, &validationReasons, &highlightSpans, &generatedAt}, extra...)...)
	if err != nil {
		return map[string]any{"processing_status": "pending"}
	}
	return map[string]any{"one_sentence": one.String, "bullet_points": jsonList(bullets.String), "long_form": long.String, "highlights": jsonList(highlights.String), "highlight_spans": jsonList(highlightSpans.String), "suggested_tags": jsonList(tags.String), "processing_status": status.String, "provider": providerName.String, "model": model.String, "prompt_version": promptVersion.String, "validator_version": validatorVersion.String, "evidence_hash": evidenceHash.String, "validation_status": validationStatus.String, "validation_reasons": jsonList(validationReasons.String), "generated_at": generatedAt.String}
}

type duplicateBookmark struct {
	Data          map[string]any
	Embedding     []float64
	EmbeddingNorm float64
	NormalizedURL string
}

type graphBookmark struct {
	ID        string
	Data      map[string]any
	Embedding []float64
	Entities  []string
	Concepts  []string
}

func (s *Service) duplicateCandidates(ctx context.Context, userID string) ([]duplicateBookmark, error) {
	space := embeddingSpaceArg(s.embedder(ctx))
	rows, err := s.db.QueryContext(ctx, `SELECT id,url,title,description,domain,favicon,thumbnail,reading_time,read_status,source,created_at,updated_at,last_accessed,view_count,version,sanitized_html,text_content,`+currentEmbeddingSQL+` FROM bookmarks WHERE user_id=? ORDER BY created_at DESC LIMIT 500`, space, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []duplicateBookmark
	for rows.Next() {
		var embedding []byte
		bm := scanBookmarkRow(rows, &embedding)
		if bm["id"] == "" {
			continue
		}
		values := parseEmbedding(embedding)
		candidates = append(candidates, duplicateBookmark{Data: bm, Embedding: values, EmbeddingNorm: embeddingNorm(values), NormalizedURL: normalizeDuplicateURL(bm["url"].(string))})
	}
	return candidates, rows.Err()
}

func (s *Service) graphBookmark(ctx context.Context, userID, bookmarkID string) (graphBookmark, error) {
	space := embeddingSpaceArg(s.embedder(ctx))
	rows, err := s.db.QueryContext(ctx, `SELECT id,url,title,description,domain,favicon,thumbnail,reading_time,read_status,source,created_at,updated_at,last_accessed,view_count,version,sanitized_html,text_content,`+currentEmbeddingSQL+` FROM bookmarks WHERE user_id=? AND id=? LIMIT 1`, space, userID, bookmarkID)
	if err != nil {
		return graphBookmark{}, err
	}
	if !rows.Next() {
		_ = rows.Close()
		return graphBookmark{}, errors.New("not found")
	}
	var embedding []byte
	data := scanBookmarkRow(rows, &embedding)
	scanErr := rows.Err()
	if err := rows.Close(); err != nil {
		return graphBookmark{}, err
	}
	if scanErr != nil {
		return graphBookmark{}, scanErr
	}
	if data["id"] == "" {
		return graphBookmark{}, errors.New("not found")
	}
	entities, err := s.graphTerms(ctx, userID, "bookmark_entities", "entity", []string{bookmarkID})
	if err != nil {
		return graphBookmark{}, err
	}
	concepts, err := s.graphTerms(ctx, userID, "bookmark_concepts", "concept", []string{bookmarkID})
	if err != nil {
		return graphBookmark{}, err
	}
	return graphBookmark{ID: bookmarkID, Data: data, Embedding: parseEmbedding(embedding), Entities: entities[bookmarkID], Concepts: concepts[bookmarkID]}, nil
}

// currentEmbeddingSQL selects a bookmark's vector only when it belongs to the
// current embedding space (bound as the first argument); stale vectors read
// as NULL so they are never compared with current ones.
const currentEmbeddingSQL = `CASE WHEN embedding_model=? THEN embedding END`

type graphSelection int

const (
	graphAllBookmarks graphSelection = iota
	// graphSemanticBookmarks keeps bookmarks with complete evidence and
	// current enrichment, with or without a current vector.
	graphSemanticBookmarks
	// graphEmbeddedBookmarks additionally requires a vector in the current
	// embedding space.
	graphEmbeddedBookmarks
)

func (s *Service) graphBookmarks(ctx context.Context, userID string, limit int, requireEmbedding bool) ([]graphBookmark, error) {
	selection := graphAllBookmarks
	if requireEmbedding {
		selection = graphEmbeddedBookmarks
	}
	return s.graphBookmarksFor(ctx, userID, limit, selection)
}

func (s *Service) graphBookmarksFor(ctx context.Context, userID string, limit int, selection graphSelection) ([]graphBookmark, error) {
	space := embeddingSpaceArg(s.embedder(ctx))
	query := `SELECT id,url,title,description,domain,favicon,thumbnail,reading_time,read_status,source,created_at,updated_at,last_accessed,view_count,version,sanitized_html,text_content,` + currentEmbeddingSQL + ` FROM bookmarks WHERE user_id=?`
	args := []any{space, userID}
	if selection != graphAllBookmarks {
		query += ` AND enrichment_version=? AND EXISTS (SELECT 1 FROM bookmark_evidence e WHERE e.bookmark_id=bookmarks.id AND e.user_id=bookmarks.user_id AND e.is_selected=1 AND e.quality_status='complete')`
		args = append(args, providers.SemanticVersion)
	}
	if selection == graphEmbeddedBookmarks {
		query += ` AND embedding IS NOT NULL AND embedding_dim>0 AND embedding_model=?`
		args = append(args, space)
	}
	query += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var bookmarks []graphBookmark
	var ids []string
	for rows.Next() {
		var embedding []byte
		data := scanBookmarkRow(rows, &embedding)
		id, _ := data["id"].(string)
		if id == "" {
			continue
		}
		bookmarks = append(bookmarks, graphBookmark{ID: id, Data: data, Embedding: parseEmbedding(embedding)})
		ids = append(ids, id)
	}
	scanErr := rows.Err()
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if scanErr != nil {
		return nil, scanErr
	}
	entities, err := s.graphTerms(ctx, userID, "bookmark_entities", "entity", ids)
	if err != nil {
		return nil, err
	}
	concepts, err := s.graphTerms(ctx, userID, "bookmark_concepts", "concept", ids)
	if err != nil {
		return nil, err
	}
	for i := range bookmarks {
		bookmarks[i].Entities = entities[bookmarks[i].ID]
		bookmarks[i].Concepts = concepts[bookmarks[i].ID]
	}
	return bookmarks, nil
}

func (s *Service) graphTerms(ctx context.Context, userID, table, column string, bookmarkIDs []string) (map[string][]string, error) {
	result := map[string][]string{}
	if len(bookmarkIDs) == 0 {
		return result, nil
	}
	allowed := map[string]map[string]bool{
		"bookmark_entities": {"entity": true},
		"bookmark_concepts": {"concept": true},
	}
	if !allowed[table][column] {
		return nil, fmt.Errorf("invalid graph term table")
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(bookmarkIDs)), ",")
	args := []any{userID}
	for _, id := range bookmarkIDs {
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT t.bookmark_id,t.%s FROM %s t WHERE t.user_id=? AND t.bookmark_id IN (%s) AND %s ORDER BY t.%s COLLATE NOCASE`, column, table, placeholders, semanticEligibilitySQL("t"), column), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var bookmarkID, term string
		if err := rows.Scan(&bookmarkID, &term); err != nil {
			return nil, err
		}
		if strings.TrimSpace(term) != "" {
			result[bookmarkID] = append(result[bookmarkID], term)
		}
	}
	return result, rows.Err()
}

func duplicatePayloads(bookmarks []duplicateBookmark) []map[string]any {
	result := make([]map[string]any, 0, len(bookmarks))
	for _, bookmark := range bookmarks {
		result = append(result, bookmark.Data)
	}
	return result
}

func parseEmbedding(raw []byte) []float64 {
	if len(raw) == 0 {
		return nil
	}
	var values []float64
	if err := json.Unmarshal(raw, &values); err == nil {
		return values
	}
	return nil
}

func cosineSimilarity(a, b []float64) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, normA, normB float64
	for i := range a {
		dot += a[i] * b[i]
		normA += a[i] * a[i]
		normB += b[i] * b[i]
	}
	if normA == 0 || normB == 0 {
		return 0
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

func embeddingNorm(values []float64) float64 {
	var norm float64
	for _, value := range values {
		norm += value * value
	}
	return norm
}

func cosineSimilarityWithNorms(a, b []float64, normA, normB float64) float64 {
	if len(a) == 0 || len(a) != len(b) || normA == 0 || normB == 0 {
		return 0
	}
	var dot float64
	for i := range a {
		dot += a[i] * b[i]
	}
	return dot / (math.Sqrt(normA) * math.Sqrt(normB))
}

func normalizeDuplicateURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Hostname() == "" {
		return strings.ToLower(strings.TrimRight(raw, "/"))
	}
	parsed.RawQuery = ""
	parsed.Fragment = ""
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	return strings.TrimRight(parsed.String(), "/")
}

func decodeMergeIDs(r *http.Request) ([]string, error) {
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, err
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err == nil {
		return ids, nil
	}
	var body struct {
		BookmarkIDs []string `json:"bookmark_ids"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	return body.BookmarkIDs, nil
}

func (s *Service) graphPayload(bookmarks []graphBookmark) map[string]any {
	entityConnections := map[string][]string{}
	conceptConnections := map[string][]string{}
	entityCounts := map[string]int{}
	conceptCounts := map[string]int{}
	nodes := make([]map[string]any, 0, len(bookmarks))
	for _, bookmark := range bookmarks {
		payload := cloneMap(bookmark.Data)
		payload["entities"] = bookmark.Entities
		payload["concepts"] = bookmark.Concepts
		nodes = append(nodes, payload)
		for _, entity := range bookmark.Entities {
			entityConnections[entity] = append(entityConnections[entity], bookmark.ID)
			entityCounts[entity]++
		}
		for _, concept := range bookmark.Concepts {
			conceptConnections[concept] = append(conceptConnections[concept], bookmark.ID)
			conceptCounts[concept]++
		}
	}
	entityImportance := graphImportance(entityCounts, len(bookmarks))
	conceptImportance := graphImportance(conceptCounts, len(bookmarks))
	related := map[string][]any{}
	for _, bookmark := range bookmarks {
		if len(bookmark.Embedding) == 0 {
			continue
		}
		items := []map[string]any{}
		for _, other := range bookmarks {
			if other.ID == bookmark.ID || len(other.Embedding) == 0 {
				continue
			}
			similarity := cosineSimilarity(bookmark.Embedding, other.Embedding)
			if similarity > 0.5 {
				items = append(items, map[string]any{"id": other.ID, "similarity": roundFloat(similarity, 3)})
			}
		}
		sort.SliceStable(items, func(i, j int) bool {
			return numberValue(items[i]["similarity"]) > numberValue(items[j]["similarity"])
		})
		if len(items) > 3 {
			items = items[:3]
		}
		for _, item := range items {
			related[bookmark.ID] = append(related[bookmark.ID], []any{item["id"], item["similarity"]})
		}
	}
	return map[string]any{
		"bookmarks":           nodes,
		"entities":            topGraphTerms(entityImportance, 50),
		"concepts":            topGraphTerms(conceptImportance, 50),
		"concept_connections": conceptConnections,
		"entity_connections":  entityConnections,
		"entity_importance":   entityImportance,
		"concept_importance":  conceptImportance,
		"related_bookmarks":   related,
		"total_bookmarks":     len(bookmarks),
		"total_entities":      len(entityCounts),
		"total_concepts":      len(conceptCounts),
	}
}

func graphImportance(counts map[string]int, totalDocs int) map[string]float64 {
	importance := map[string]float64{}
	for term, count := range counts {
		if count == 0 {
			continue
		}
		idf := math.Log(float64(totalDocs+1)/float64(count+1)) + 1
		connectionScore := math.Log(float64(count) + 1)
		importance[term] = roundFloat(idf*connectionScore, 3)
	}
	return importance
}

func topGraphTerms(importance map[string]float64, limit int) []string {
	type termScore struct {
		Term  string
		Score float64
	}
	terms := make([]termScore, 0, len(importance))
	for term, score := range importance {
		terms = append(terms, termScore{Term: term, Score: score})
	}
	sort.SliceStable(terms, func(i, j int) bool {
		if terms[i].Score == terms[j].Score {
			return strings.ToLower(terms[i].Term) < strings.ToLower(terms[j].Term)
		}
		return terms[i].Score > terms[j].Score
	})
	if len(terms) > limit {
		terms = terms[:limit]
	}
	result := make([]string, 0, len(terms))
	for _, term := range terms {
		result = append(result, term.Term)
	}
	return result
}

func rankGraphSearch(query string, queryEmbedding []float64, bookmarks []graphBookmark) ([]map[string]any, float64) {
	queryTokens := tokenize(query)
	semanticScores := map[string]float64{}
	rawScores := []float64{}
	for _, bookmark := range bookmarks {
		score := 0.0
		if len(queryEmbedding) > 0 && len(bookmark.Embedding) == len(queryEmbedding) {
			score = cosineSimilarity(queryEmbedding, bookmark.Embedding)
		} else {
			score = lexicalGraphScore(queryTokens, bookmark)
		}
		semanticScores[bookmark.ID] = score
		rawScores = append(rawScores, score)
	}
	threshold := adaptiveThreshold(rawScores)
	entityIDF := entityIDF(bookmarks)
	results := []map[string]any{}
	for _, bookmark := range bookmarks {
		semantic := semanticScores[bookmark.ID]
		if semantic < threshold {
			continue
		}
		entityScore := entityBoost(queryTokens, appendStringSlices(bookmark.Entities, bookmark.Concepts), entityIDF)
		textScore := lexicalGraphScore(queryTokens, bookmark)
		rrf := semantic
		if entityScore > 0 {
			rrf += entityScore
		}
		if textScore > 0 {
			rrf += textScore * 0.25
		}
		payload := cloneMap(bookmark.Data)
		payload["entities"] = bookmark.Entities
		payload["concepts"] = bookmark.Concepts
		payload["similarity_score"] = roundFloat(semantic, 4)
		payload["entity_score"] = roundFloat(entityScore, 4)
		payload["rrf_score"] = roundFloat(rrf, 4)
		results = append(results, payload)
	}
	sort.SliceStable(results, func(i, j int) bool {
		if numberValue(results[i]["rrf_score"]) == numberValue(results[j]["rrf_score"]) {
			return results[i]["created_at"].(string) > results[j]["created_at"].(string)
		}
		return numberValue(results[i]["rrf_score"]) > numberValue(results[j]["rrf_score"])
	})
	return results, threshold
}

func adaptiveThreshold(scores []float64) float64 {
	if len(scores) == 0 {
		return 0.15
	}
	total := 0.0
	for _, score := range scores {
		total += score
	}
	mean := total / float64(len(scores))
	var variance float64
	for _, score := range scores {
		diff := score - mean
		variance += diff * diff
	}
	threshold := mean - math.Sqrt(variance/float64(len(scores)))
	if threshold < 0.10 {
		return 0.10
	}
	return threshold
}

func lexicalGraphScore(queryTokens []string, bookmark graphBookmark) float64 {
	if len(queryTokens) == 0 {
		return 0
	}
	text := strings.ToLower(strings.Join([]string{
		stringValue(bookmark.Data["title"]),
		stringValue(bookmark.Data["description"]),
		stringValue(bookmark.Data["domain"]),
		stringValue(bookmark.Data["text_content"]),
		strings.Join(bookmark.Entities, " "),
		strings.Join(bookmark.Concepts, " "),
	}, " "))
	matches := 0
	for _, token := range queryTokens {
		if strings.Contains(text, token) {
			matches++
		}
	}
	return float64(matches) / float64(len(queryTokens))
}

func entityIDF(bookmarks []graphBookmark) map[string]float64 {
	counts := map[string]int{}
	for _, bookmark := range bookmarks {
		seen := map[string]bool{}
		for _, term := range appendStringSlices(bookmark.Entities, bookmark.Concepts) {
			normalized := strings.ToLower(term)
			if normalized != "" && !seen[normalized] {
				counts[normalized]++
				seen[normalized] = true
			}
		}
	}
	idf := map[string]float64{}
	total := len(bookmarks)
	for term, count := range counts {
		idf[term] = math.Log(float64(total+1) / float64(count+1))
	}
	return idf
}

func entityBoost(tokens []string, terms []string, idf map[string]float64) float64 {
	score := 0.0
	for _, term := range terms {
		normalized := strings.ToLower(term)
		for _, token := range tokens {
			if strings.Contains(normalized, token) {
				score += idf[normalized] + 1
				break
			}
		}
	}
	return score
}

func expandGraphQuery(query string, maxExpansions int, bookmarks []graphBookmark) map[string]any {
	queryTokens := tokenize(query)
	entityToBookmarks := map[string]map[string]bool{}
	conceptToBookmarks := map[string]map[string]bool{}
	for _, bookmark := range bookmarks {
		for _, entity := range bookmark.Entities {
			addTermBookmark(entityToBookmarks, entity, bookmark.ID)
		}
		for _, concept := range bookmark.Concepts {
			addTermBookmark(conceptToBookmarks, concept, bookmark.ID)
		}
	}
	directEntities := directGraphMatches(queryTokens, entityToBookmarks)
	directConcepts := directGraphMatches(queryTokens, conceptToBookmarks)
	matchedBookmarkIDs := map[string]bool{}
	for _, entity := range directEntities {
		for id := range entityToBookmarks[entity] {
			matchedBookmarkIDs[id] = true
		}
	}
	for _, concept := range directConcepts {
		for id := range conceptToBookmarks[concept] {
			matchedBookmarkIDs[id] = true
		}
	}
	coEntities := map[string]int{}
	coConcepts := map[string]int{}
	directEntitySet := stringSet(directEntities)
	directConceptSet := stringSet(directConcepts)
	for _, bookmark := range bookmarks {
		if !matchedBookmarkIDs[bookmark.ID] {
			continue
		}
		for _, entity := range bookmark.Entities {
			if !directEntitySet[entity] {
				coEntities[entity]++
			}
		}
		for _, concept := range bookmark.Concepts {
			if !directConceptSet[concept] {
				coConcepts[concept]++
			}
		}
	}
	expansions := []map[string]any{}
	for _, entity := range firstStrings(directEntities, 5) {
		expansions = append(expansions, map[string]any{"term": entity, "type": "entity", "source": "direct_match", "relevance": 1.0})
	}
	for _, concept := range firstStrings(directConcepts, 5) {
		expansions = append(expansions, map[string]any{"term": concept, "type": "concept", "source": "direct_match", "relevance": 1.0})
	}
	topEntities := topCountTerms(coEntities, maxExpansions)
	topConcepts := topCountTerms(coConcepts, maxExpansions)
	for _, term := range firstStrings(topEntities, 5) {
		expansions = append(expansions, map[string]any{"term": term, "type": "entity", "source": "co_occurrence", "relevance": roundFloat(min(float64(coEntities[term])/5, 0.8), 2)})
	}
	for _, term := range firstStrings(topConcepts, 5) {
		expansions = append(expansions, map[string]any{"term": term, "type": "concept", "source": "co_occurrence", "relevance": roundFloat(min(float64(coConcepts[term])/5, 0.8), 2)})
	}
	sort.SliceStable(expansions, func(i, j int) bool {
		return numberValue(expansions[i]["relevance"]) > numberValue(expansions[j]["relevance"])
	})
	if len(expansions) > maxExpansions {
		expansions = expansions[:maxExpansions]
	}
	return map[string]any{
		"query":                   query,
		"expansions":              expansions,
		"related_entities":        appendStringSlices(firstStrings(directEntities, 10), firstStrings(topEntities, 5)),
		"related_concepts":        appendStringSlices(firstStrings(directConcepts, 10), firstStrings(topConcepts, 5)),
		"total_entities_searched": len(entityToBookmarks),
		"total_concepts_searched": len(conceptToBookmarks),
	}
}

func addTermBookmark(index map[string]map[string]bool, term, bookmarkID string) {
	term = strings.TrimSpace(term)
	if term == "" {
		return
	}
	if index[term] == nil {
		index[term] = map[string]bool{}
	}
	index[term][bookmarkID] = true
}

func directGraphMatches(tokens []string, index map[string]map[string]bool) []string {
	var matches []string
	for term := range index {
		normalized := strings.ToLower(term)
		for _, token := range tokens {
			if strings.Contains(normalized, token) {
				matches = append(matches, term)
				break
			}
		}
	}
	sort.Strings(matches)
	return matches
}

func topCountTerms(counts map[string]int, limit int) []string {
	terms := make([]string, 0, len(counts))
	for term := range counts {
		terms = append(terms, term)
	}
	sort.SliceStable(terms, func(i, j int) bool {
		if counts[terms[i]] == counts[terms[j]] {
			return strings.ToLower(terms[i]) < strings.ToLower(terms[j])
		}
		return counts[terms[i]] > counts[terms[j]]
	})
	if len(terms) > limit {
		terms = terms[:limit]
	}
	return terms
}

func firstStrings(values []string, limit int) []string {
	if len(values) > limit {
		return values[:limit]
	}
	return values
}

func stringSet(values []string) map[string]bool {
	result := map[string]bool{}
	for _, value := range values {
		result[value] = true
	}
	return result
}

func appendStringSlices(a, b []string) []string {
	result := make([]string, 0, len(a)+len(b))
	result = append(result, a...)
	result = append(result, b...)
	return result
}

func tokenize(value string) []string {
	fields := strings.FieldsFunc(strings.ToLower(value), func(r rune) bool {
		return !(r >= 'a' && r <= 'z') && !(r >= '0' && r <= '9')
	})
	var tokens []string
	seen := map[string]bool{}
	for _, field := range fields {
		if len(field) < 2 || seen[field] {
			continue
		}
		tokens = append(tokens, field)
		seen[field] = true
	}
	return tokens
}

func cloneMap(value map[string]any) map[string]any {
	result := make(map[string]any, len(value))
	for key, item := range value {
		result[key] = item
	}
	return result
}

func stringValue(value any) string {
	raw, _ := value.(string)
	return raw
}

func roundFloat(value float64, precision int) float64 {
	multiplier := math.Pow10(precision)
	return math.Round(value*multiplier) / multiplier
}

func ownedBookmarkIDs(ctx context.Context, tx *sql.Tx, userID string, requested []string) ([]string, error) {
	owned := []string{}
	for _, id := range requested {
		var found string
		err := tx.QueryRowContext(ctx, `SELECT id FROM bookmarks WHERE id=? AND user_id=?`, id, userID).Scan(&found)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return nil, err
		}
		owned = append(owned, found)
	}
	return owned, nil
}

func mergeBookmarkRows(ctx context.Context, tx *sql.Tx, userID, keepID string, deleteIDs []string, ftsEnabled bool) error {
	for _, deleteID := range deleteIDs {
		if err := mergeOneBookmark(ctx, tx, userID, keepID, deleteID, ftsEnabled); err != nil {
			return err
		}
	}
	return nil
}

func mergeOneBookmark(ctx context.Context, tx *sql.Tx, userID, keepID, deleteID string, ftsEnabled bool) error {
	var keepTitle, keepDescription, keepFavicon, keepThumbnail, keepHTML, keepText, keepLast sql.NullString
	var keepRead sql.NullBool
	var keepReading, keepViews sql.NullInt64
	err := tx.QueryRowContext(ctx, `SELECT title,description,favicon,thumbnail,sanitized_html,text_content,last_accessed,read_status,reading_time,view_count FROM bookmarks WHERE id=? AND user_id=?`, keepID, userID).Scan(&keepTitle, &keepDescription, &keepFavicon, &keepThumbnail, &keepHTML, &keepText, &keepLast, &keepRead, &keepReading, &keepViews)
	if err != nil {
		return err
	}
	var dupTitle, dupDescription, dupFavicon, dupThumbnail, dupHTML, dupText, dupLast sql.NullString
	var dupRead sql.NullBool
	var dupReading, dupViews sql.NullInt64
	err = tx.QueryRowContext(ctx, `SELECT title,description,favicon,thumbnail,sanitized_html,text_content,last_accessed,read_status,reading_time,view_count FROM bookmarks WHERE id=? AND user_id=?`, deleteID, userID).Scan(&dupTitle, &dupDescription, &dupFavicon, &dupThumbnail, &dupHTML, &dupText, &dupLast, &dupRead, &dupReading, &dupViews)
	if err != nil {
		return err
	}
	mergedTitle := preferString(keepTitle, dupTitle)
	mergedDescription := preferString(keepDescription, dupDescription)
	mergedFavicon := preferString(keepFavicon, dupFavicon)
	mergedThumbnail := preferPortableMediaString(keepThumbnail, dupThumbnail)
	mergedHTML := preferPortableMediaString(keepHTML, dupHTML)
	mergedText := preferString(keepText, dupText)
	mergedLast := maxTimeString(keepLast, dupLast)
	mergedRead := keepRead.Bool || dupRead.Bool
	mergedReading := max(keepReading.Int64, dupReading.Int64)
	mergedViews := keepViews.Int64 + dupViews.Int64
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := tx.ExecContext(ctx, `UPDATE bookmarks SET title=?,description=?,favicon=?,thumbnail=?,sanitized_html=?,text_content=?,last_accessed=?,read_status=?,reading_time=?,view_count=?,version=version+1,updated_at=? WHERE id=? AND user_id=?`, mergedTitle, mergedDescription, nullableStringValue(mergedFavicon), nullableStringValue(mergedThumbnail), nullableStringValue(mergedHTML), nullableStringValue(mergedText), nullableStringValue(mergedLast), mergedRead, mergedReading, mergedViews, now, keepID, userID); err != nil {
		return err
	}
	for _, stmt := range []string{
		`UPDATE OR IGNORE collection_bookmarks SET bookmark_id=? WHERE bookmark_id=? AND user_id=?`,
		`UPDATE OR IGNORE bookmark_accesses SET bookmark_id=? WHERE bookmark_id=? AND user_id=?`,
		`UPDATE OR IGNORE bookmark_entities SET bookmark_id=? WHERE bookmark_id=? AND user_id=?`,
		`UPDATE OR IGNORE bookmark_concepts SET bookmark_id=? WHERE bookmark_id=? AND user_id=?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, keepID, deleteID, userID); err != nil {
			return err
		}
	}
	if err := mergeSummary(ctx, tx, userID, keepID, deleteID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM ai_summaries WHERE bookmark_id=? AND user_id=?`, deleteID, userID); err != nil {
		return err
	}
	if err := cleanupDeletedItemTx(ctx, tx, userID, "bookmark", deleteID, ftsEnabled); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM bookmarks WHERE id=? AND user_id=?`, deleteID, userID)
	return err
}

func preferPortableMediaString(primary, secondary sql.NullString) string {
	if primary.Valid && strings.TrimSpace(primary.String) != "" {
		return primary.String
	}
	if secondary.Valid && !strings.Contains(secondary.String, "/api/media/") {
		return secondary.String
	}
	return ""
}

func mergeSummary(ctx context.Context, tx *sql.Tx, userID, keepID, deleteID string) error {
	var keepStatus sql.NullString
	_ = tx.QueryRowContext(ctx, `SELECT processing_status FROM ai_summaries WHERE bookmark_id=? AND user_id=?`, keepID, userID).Scan(&keepStatus)
	var dupID, dupOne, dupBullets, dupLong, dupHighlights, dupTags, dupStatus sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT id,one_sentence,bullet_points_json,long_form,highlights_json,suggested_tags_json,processing_status FROM ai_summaries WHERE bookmark_id=? AND user_id=?`, deleteID, userID).Scan(&dupID, &dupOne, &dupBullets, &dupLong, &dupHighlights, &dupTags, &dupStatus)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if keepStatus.String == "completed" {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339)
	_, err = tx.ExecContext(ctx, `INSERT INTO ai_summaries(id,bookmark_id,user_id,one_sentence,bullet_points_json,long_form,highlights_json,suggested_tags_json,processing_status,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT(bookmark_id) DO UPDATE SET one_sentence=excluded.one_sentence,bullet_points_json=excluded.bullet_points_json,long_form=excluded.long_form,highlights_json=excluded.highlights_json,suggested_tags_json=excluded.suggested_tags_json,processing_status=excluded.processing_status,updated_at=excluded.updated_at`,
		ids.New(), keepID, userID, dupOne.String, fallback(dupBullets.String, "[]"), dupLong.String, fallback(dupHighlights.String, "[]"), fallback(dupTags.String, "[]"), fallback(dupStatus.String, "completed"), now, now)
	return err
}

func preferString(primary, secondary sql.NullString) string {
	if primary.Valid && strings.TrimSpace(primary.String) != "" {
		return primary.String
	}
	return secondary.String
}

func nullableStringValue(value string) any {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	return value
}

func maxTimeString(a, b sql.NullString) string {
	if !a.Valid || a.String == "" {
		return b.String
	}
	if !b.Valid || b.String == "" {
		return a.String
	}
	ta, errA := time.Parse(time.RFC3339, a.String)
	tb, errB := time.Parse(time.RFC3339, b.String)
	if errA != nil || errB != nil {
		return a.String
	}
	if tb.After(ta) {
		return b.String
	}
	return a.String
}

type resurfacingCandidate struct {
	Bookmark        map[string]any
	Score           float64
	DaysSinceAccess int
}

func (s *Service) resurfacingCandidates(ctx context.Context, userID string, capCount int) ([]resurfacingCandidate, error) {
	now := time.Now().UTC()
	rows, err := s.db.QueryContext(ctx, `SELECT id,url,title,description,domain,favicon,thumbnail,reading_time,read_status,source,created_at,updated_at,last_accessed,view_count,version,sanitized_html,text_content FROM bookmarks WHERE user_id=? AND resurfacing_archived=0 AND (resurfacing_snoozed_until IS NULL OR resurfacing_snoozed_until='' OR resurfacing_snoozed_until<=?) ORDER BY created_at DESC LIMIT ?`, userID, now.Format(time.RFC3339), capCount)
	if err != nil {
		return nil, err
	}
	var bookmarks []map[string]any
	for rows.Next() {
		bm := scanBookmarkRow(rows)
		bookmarks = append(bookmarks, bm)
	}
	scanErr := rows.Err()
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if scanErr != nil {
		return nil, scanErr
	}
	var candidates []resurfacingCandidate
	for _, bm := range bookmarks {
		if bm["title"] == "" {
			continue
		}
		days := daysSinceString(bm["last_accessed"])
		if bm["last_accessed"] == nil {
			days = daysSinceString(bm["created_at"])
		}
		if days < 1 {
			continue
		}
		summary := s.summary(ctx, userID, bm["id"].(string))
		score, breakdown := resurfacingScore(bm, summary, days)
		bm["ai_summary"] = summary
		bm["resurfacing_score"] = score
		bm["resurfacing_breakdown"] = breakdown
		bm["resurfacing_reason"] = resurfacingReason(bm, breakdown, days)
		bm["days_since_access"] = days
		candidates = append(candidates, resurfacingCandidate{Bookmark: bm, Score: score, DaysSinceAccess: days})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		return candidates[i].Score > candidates[j].Score
	})
	return candidates, nil
}

func resurfacingScore(bookmark map[string]any, summary map[string]any, daysSinceAccess int) (float64, map[string]float64) {
	breakdown := map[string]float64{}
	ageScore := 0.0
	if daysSinceAccess >= 7 && daysSinceAccess <= 90 {
		ageScore = min(float64(daysSinceAccess)/10, 10)
	} else if daysSinceAccess > 90 {
		ageScore = 10
	}
	breakdown["age"] = ageScore
	viewCount := numberValue(bookmark["view_count"])
	breakdown["engagement"] = min(viewCount*2, 10)
	quality := 0.0
	if one, _ := summary["one_sentence"].(string); one != "" {
		quality += 3
	}
	if tags, ok := summary["suggested_tags"].([]any); ok && len(tags) > 0 {
		quality += 2
	}
	breakdown["quality"] = quality
	readingTime := numberValue(bookmark["reading_time"])
	if readingTime > 0 && readingTime <= 10 {
		breakdown["reading_time"] = 10 - readingTime
	} else {
		breakdown["reading_time"] = 0
	}
	spaced := 0.0
	for _, interval := range []int{1, 3, 7, 14, 30} {
		delta := daysSinceAccess - interval
		if delta < 0 {
			delta = -delta
		}
		if delta == 0 {
			spaced = 15
			break
		}
		if delta <= 1 && spaced < 10 {
			spaced = 10
		}
	}
	breakdown["spaced_repetition"] = spaced
	total := 0.0
	for _, value := range breakdown {
		total += value
	}
	breakdown["total"] = total
	return total, breakdown
}

func resurfacingReason(bookmark map[string]any, breakdown map[string]float64, daysSinceAccess int) string {
	reasons := []string{}
	if breakdown["spaced_repetition"] >= 10 {
		switch daysSinceAccess {
		case 1:
			reasons = append(reasons, "Review from yesterday")
		case 7:
			reasons = append(reasons, "Weekly review")
		case 30:
			reasons = append(reasons, "Monthly review")
		default:
			reasons = append(reasons, fmt.Sprintf("Optimal review timing (%d days)", daysSinceAccess))
		}
	} else if breakdown["age"] >= 5 {
		if daysSinceAccess >= 30 {
			reasons = append(reasons, fmt.Sprintf("Not opened in %d days", daysSinceAccess))
		} else {
			reasons = append(reasons, "Time to revisit")
		}
	}
	if numberValue(bookmark["view_count"]) >= 3 {
		reasons = append(reasons, fmt.Sprintf("You've found this valuable (%.0f views)", numberValue(bookmark["view_count"])))
	}
	if rt := numberValue(bookmark["reading_time"]); rt > 0 && rt <= 5 {
		reasons = append(reasons, fmt.Sprintf("Quick %.0f min read", rt))
	}
	if len(reasons) == 0 {
		return "Worth another look"
	}
	if len(reasons) > 2 {
		reasons = reasons[:2]
	}
	return strings.Join(reasons, " • ")
}

func (s *Service) bookmarkExists(ctx context.Context, userID, bookmarkID string) bool {
	var exists int
	_ = s.db.QueryRowContext(ctx, `SELECT 1 FROM bookmarks WHERE id=? AND user_id=?`, bookmarkID, userID).Scan(&exists)
	return exists == 1
}

func queryInt(r *http.Request, key string, fallbackValue, minValue, maxValue int) int {
	value := fallbackValue
	if raw := r.URL.Query().Get(key); raw != "" {
		_, _ = fmt.Sscanf(raw, "%d", &value)
	}
	if value < minValue {
		return minValue
	}
	if value > maxValue {
		return maxValue
	}
	return value
}

func daysSinceString(value any) int {
	raw, ok := value.(string)
	if !ok || raw == "" {
		return 30
	}
	parsed, err := time.Parse(time.RFC3339, raw)
	if err != nil {
		return 30
	}
	return int(time.Since(parsed).Hours() / 24)
}

func numberValue(value any) float64 {
	switch typed := value.(type) {
	case int:
		return float64(typed)
	case int64:
		return float64(typed)
	case float64:
		return typed
	default:
		return 0
	}
}

type scanner interface {
	Scan(dest ...any) error
}

func scanBookmarkRow(row scanner, extra ...any) map[string]any {
	var id, urlv, title, description, domain, favicon, thumbnail, source, created, updated, lastAccessed, html, text sql.NullString
	var readingTime, viewCount, version sql.NullInt64
	var readStatus sql.NullBool
	dest := []any{&id, &urlv, &title, &description, &domain, &favicon, &thumbnail, &readingTime, &readStatus, &source, &created, &updated, &lastAccessed, &viewCount, &version, &html, &text}
	err := row.Scan(append(dest, extra...)...)
	if err != nil {
		return map[string]any{"id": ""}
	}
	return map[string]any{"id": id.String, "url": urlv.String, "title": title.String, "description": description.String, "domain": domain.String, "favicon": nullString(favicon), "thumbnail": nullString(thumbnail), "reading_time": readingTime.Int64, "read_status": readStatus.Bool, "source": source.String, "created_at": created.String, "updated_at": updated.String, "last_accessed": nullString(lastAccessed), "view_count": viewCount.Int64, "version": version.Int64, "html_content": sanitize.HTML(html.String), "text_content": text.String}
}

func count(ctx context.Context, db *sql.DB, table, userID string) int {
	query := `SELECT COUNT(*) FROM ` + table
	args := []any{}
	if userID != "" {
		query += ` WHERE user_id=?`
		args = append(args, userID)
	}
	var n int
	_ = db.QueryRowContext(ctx, query, args...).Scan(&n)
	return n
}

func jsonList(raw string) []any {
	var result []any
	if raw == "" {
		return result
	}
	_ = json.Unmarshal([]byte(raw), &result)
	return result
}

func nullString(value sql.NullString) any {
	if !value.Valid || value.String == "" {
		return nil
	}
	return value.String
}

func fallback(value, fallback string) string {
	if strings.TrimSpace(value) == "" {
		return fallback
	}
	return strings.TrimSpace(value)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

func appendAnswerPart(parts *[]string, seen map[string]struct{}, value any, maxParts int) {
	if len(*parts) >= maxParts {
		return
	}
	switch typed := value.(type) {
	case string:
		appendAnswerString(parts, seen, typed)
	case []any:
		for _, item := range typed {
			if len(*parts) >= maxParts {
				return
			}
			appendAnswerPart(parts, seen, item, maxParts)
		}
	}
}

func appendAnswerString(parts *[]string, seen map[string]struct{}, value string) {
	cleaned := strings.TrimSpace(strings.Join(strings.Fields(value), " "))
	if len(cleaned) < 2 {
		return
	}
	cleaned = truncateAnswerPart(cleaned, 240)
	key := strings.ToLower(cleaned)
	if _, ok := seen[key]; ok {
		return
	}
	seen[key] = struct{}{}
	*parts = append(*parts, cleaned)
}

func truncateAnswerPart(value string, maxRunes int) string {
	runes := []rune(value)
	if len(runes) <= maxRunes {
		return value
	}
	return strings.TrimSpace(string(runes[:maxRunes])) + "..."
}

func searchSnippet(query, text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if len(text) <= 320 {
		return text
	}
	lowerText := strings.ToLower(text)
	start := 0
	for _, term := range strings.Fields(strings.ToLower(query)) {
		if len(term) < 2 {
			continue
		}
		if idx := strings.Index(lowerText, term); idx >= 0 {
			start = idx - 110
			if start < 0 {
				start = 0
			}
			break
		}
	}
	end := start + 320
	if end > len(text) {
		end = len(text)
	}
	prefix := ""
	if start > 0 {
		prefix = "..."
	}
	suffix := ""
	if end < len(text) {
		suffix = "..."
	}
	return prefix + strings.TrimSpace(text[start:end]) + suffix
}

func readingTime(text string) int {
	words := len(strings.Fields(text))
	if words == 0 {
		return 0
	}
	const wordsPerMinute = 238
	return max(1, (words+wordsPerMinute-1)/wordsPerMinute)
}

func decodeJSON(r *http.Request, dst any) error {
	return json.NewDecoder(r.Body).Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]any{"detail": message})
}
