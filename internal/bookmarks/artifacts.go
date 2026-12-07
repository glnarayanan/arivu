package bookmarks

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/glnarayanan/arivu/internal/assets"
	"github.com/glnarayanan/arivu/internal/auth"
	"golang.org/x/net/html"
)

var ErrArtifactQuota = errors.New("artifact quota exceeded")

const archivedHTMLPreviewLimit int64 = 8 << 20

func (s *Service) ReconcileAssets(ctx context.Context, store *assets.Store, grace time.Duration, limit int) (assets.ReconcileReport, error) {
	s.artifactMu.Lock()
	defer s.artifactMu.Unlock()
	rows, err := s.db.QueryContext(ctx, `SELECT storage_key FROM artifacts WHERE deleted_at IS NULL
		UNION SELECT storage_key FROM public_share_artifacts
		UNION SELECT storage_key FROM bookmark_media WHERE deleted_at IS NULL
		UNION SELECT storage_key FROM public_share_media`)
	if err != nil {
		return assets.ReconcileReport{}, err
	}
	refs := make(map[string]struct{})
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			rows.Close()
			return assets.ReconcileReport{}, err
		}
		refs[key] = struct{}{}
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return assets.ReconcileReport{}, err
	}
	return store.Reconcile(refs, grace, time.Now(), limit)
}

func (s *Service) commitArtifact(ctx context.Context, id, userID, bookmarkID, attemptID, evidenceID, kind, mime string, size int64, digest, key string) error {
	return s.commitArtifactBatch(ctx, id, userID, bookmarkID, attemptID, "", evidenceID, kind, mime, size, digest, key, false)
}

func (s *Service) commitStagedArtifact(ctx context.Context, id, userID, bookmarkID, attemptID, batchID, evidenceID, kind, mime string, size int64, digest, key string) error {
	return s.commitArtifactBatch(ctx, id, userID, bookmarkID, attemptID, batchID, evidenceID, kind, mime, size, digest, key, true)
}

func (s *Service) commitArtifactBatch(ctx context.Context, id, userID, bookmarkID, attemptID, batchID, evidenceID, kind, mime string, size int64, digest, key string, staged bool) error {
	s.artifactMu.Lock()
	defer s.artifactMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var existingActive int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM artifacts WHERE capture_attempt_id=? AND artifact_type=? AND is_staged=0 AND deleted_at IS NULL`, attemptID, kind).Scan(&existingActive); err != nil {
		return err
	}
	if existingActive > 0 {
		return tx.Commit()
	}
	replacementBookmarkID := ""
	if staged {
		var stagedMedia int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM bookmark_media WHERE user_id=? AND bookmark_id=? AND capture_batch_id=? AND is_staged=1 AND deleted_at IS NULL`, userID, bookmarkID, batchID).Scan(&stagedMedia); err != nil {
			return err
		}
		if stagedMedia > 0 {
			replacementBookmarkID = bookmarkID
		}
	}
	var used int64
	if used, err = usedAssetBytesReplacingBookmark(ctx, tx, userID, replacementBookmarkID); err != nil {
		return err
	}
	if s.artifactQuota > 0 && (size > s.artifactQuota || used > s.artifactQuota-size) {
		return ErrArtifactQuota
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO artifacts(id,user_id,bookmark_id,capture_attempt_id,capture_batch_id,evidence_id,artifact_type,mime_type,byte_size,sha256,storage_key,is_staged,created_at)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(capture_attempt_id,artifact_type) DO UPDATE SET capture_batch_id=excluded.capture_batch_id,evidence_id=excluded.evidence_id,mime_type=excluded.mime_type,byte_size=excluded.byte_size,sha256=excluded.sha256,storage_key=excluded.storage_key,is_staged=excluded.is_staged,created_at=excluded.created_at,deleted_at=NULL`, id, userID, bookmarkID, attemptID, batchID, evidenceID, kind, mime, size, digest, key, staged, nowString())
	if err != nil {
		return err
	}
	return tx.Commit()
}

func usedAssetBytesReplacingBookmark(ctx context.Context, tx *sql.Tx, userID, replacementBookmarkID string) (int64, error) {
	var used int64
	err := tx.QueryRowContext(ctx, `SELECT
		COALESCE((SELECT SUM(byte_size) FROM artifacts WHERE user_id=? AND deleted_at IS NULL),0)+
		COALESCE((SELECT SUM(byte_size) FROM bookmark_media WHERE user_id=? AND deleted_at IS NULL AND (?='' OR bookmark_id<>? OR is_staged=1)),0)`, userID, userID, replacementBookmarkID, replacementBookmarkID).Scan(&used)
	return used, err
}

func (s *Service) captureAttempts(ctx context.Context, userID, bookmarkID string) []map[string]any {
	rows, err := s.db.QueryContext(ctx, `SELECT id,COALESCE(retry_of_id,''),status,requested_url,final_url,engine,engine_version,error_code,queued_at,COALESCE(started_at,''),COALESCE(finished_at,'') FROM capture_attempts WHERE user_id=? AND bookmark_id=? ORDER BY queued_at DESC`, userID, bookmarkID)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, retry, status, requested, final, engine, version, code, queued, started, finished string
		if err := rows.Scan(&id, &retry, &status, &requested, &final, &engine, &version, &code, &queued, &started, &finished); err != nil {
			log.Printf("capture attempt row skipped for bookmark %s: %v", bookmarkID, err)
			continue
		}
		out = append(out, map[string]any{"id": id, "retry_of_id": retry, "status": status, "requested_url": requested, "final_url": final, "engine": engine, "engine_version": version, "error_code": code, "queued_at": queued, "started_at": started, "finished_at": finished})
	}
	return out
}

func (s *Service) bookmarkArtifacts(ctx context.Context, userID, bookmarkID string) []map[string]any {
	rows, err := s.db.QueryContext(ctx, `SELECT id,capture_attempt_id,COALESCE(evidence_id,''),artifact_type,mime_type,byte_size,sha256,created_at FROM artifacts WHERE user_id=? AND bookmark_id=? AND is_staged=0 AND deleted_at IS NULL ORDER BY created_at DESC`, userID, bookmarkID)
	if err != nil {
		return []map[string]any{}
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, attempt, evidence, kind, mime, digest, created string
		var size int64
		if err := rows.Scan(&id, &attempt, &evidence, &kind, &mime, &size, &digest, &created); err != nil {
			log.Printf("artifact row skipped: %v", err)
			continue
		}
		artifact := map[string]any{"id": id, "capture_attempt_id": attempt, "evidence_id": evidence, "type": kind, "mime_type": mime, "byte_size": size, "sha256": digest, "created_at": created, "download_url": "/api/artifacts/" + id + "/content"}
		if kind == "self_contained_html" && size <= archivedHTMLPreviewLimit {
			artifact["preview_url"] = "/api/artifacts/" + id + "/content?view=1"
		}
		out = append(out, artifact)
	}
	return out
}

func (s *Service) captureStatus(ctx context.Context, userID, bookmarkID string) string {
	var status string
	if s.db.QueryRowContext(ctx, `SELECT status FROM capture_attempts WHERE user_id=? AND bookmark_id=? ORDER BY queued_at DESC LIMIT 1`, userID, bookmarkID).Scan(&status) != nil {
		return "saved"
	}
	if status == "complete" {
		var preserved int
		_ = s.db.QueryRowContext(ctx, `SELECT
			EXISTS(SELECT 1 FROM bookmark_media WHERE user_id=? AND bookmark_id=? AND is_staged=0 AND deleted_at IS NULL)
			OR EXISTS(SELECT 1 FROM artifacts WHERE user_id=? AND bookmark_id=? AND artifact_type IN ('screenshot','pdf','self_contained_html') AND is_staged=0 AND deleted_at IS NULL)`,
			userID, bookmarkID, userID, bookmarkID).Scan(&preserved)
		if preserved != 0 {
			return "preserved"
		}
		return "saved"
	}
	if status == "partial" {
		return "partially_preserved"
	}
	if status == "queued" || status == "running" {
		return "processing"
	}
	return status
}

func (s *Service) captureStatuses(ctx context.Context, userID string, bookmarkIDs []string) map[string]string {
	result := make(map[string]string, len(bookmarkIDs))
	for _, id := range bookmarkIDs {
		result[id] = "saved"
	}
	if len(bookmarkIDs) == 0 {
		return result
	}
	args := make([]any, 0, len(bookmarkIDs)+1)
	args = append(args, userID)
	for _, id := range bookmarkIDs {
		args = append(args, id)
	}
	query := `WITH latest AS (SELECT bookmark_id,status,ROW_NUMBER() OVER (PARTITION BY bookmark_id ORDER BY queued_at DESC) rn FROM capture_attempts WHERE user_id=? AND bookmark_id IN (` + strings.TrimSuffix(strings.Repeat("?,", len(bookmarkIDs)), ",") + `))
		SELECT bookmark_id,status,CASE WHEN status='complete' THEN (EXISTS(SELECT 1 FROM bookmark_media m WHERE m.user_id=? AND m.bookmark_id=latest.bookmark_id AND m.is_staged=0 AND m.deleted_at IS NULL) OR EXISTS(SELECT 1 FROM artifacts a WHERE a.user_id=? AND a.bookmark_id=latest.bookmark_id AND a.artifact_type IN ('screenshot','pdf','self_contained_html') AND a.is_staged=0 AND a.deleted_at IS NULL)) ELSE 0 END FROM latest WHERE rn=1`
	args = append(args, userID, userID)
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return result
	}
	defer rows.Close()
	for rows.Next() {
		var id, status string
		var preserved bool
		if rows.Scan(&id, &status, &preserved) != nil {
			continue
		}
		switch status {
		case "complete":
			if preserved {
				result[id] = "preserved"
			}
		case "partial":
			result[id] = "partially_preserved"
		case "queued", "running":
			result[id] = "processing"
		default:
			result[id] = status
		}
	}
	return result
}

func (s *Service) ArtifactMetadata(w http.ResponseWriter, r *http.Request, user auth.User) {
	var id, bookmarkID, kind, mime, digest, created string
	var size int64
	err := s.db.QueryRowContext(r.Context(), `SELECT id,bookmark_id,artifact_type,mime_type,byte_size,sha256,created_at FROM artifacts WHERE id=? AND user_id=? AND is_staged=0 AND deleted_at IS NULL`, r.PathValue("id"), user.ID).Scan(&id, &bookmarkID, &kind, &mime, &size, &digest, &created)
	if errors.Is(err, sql.ErrNoRows) {
		writeError(w, 404, "Artifact not found")
		return
	}
	if err != nil {
		writeError(w, 500, "Could not load artifact")
		return
	}
	writeJSON(w, 200, map[string]any{"id": id, "bookmark_id": bookmarkID, "type": kind, "mime_type": mime, "byte_size": size, "sha256": digest, "created_at": created})
}

func (s *Service) ArtifactContent(w http.ResponseWriter, r *http.Request, user auth.User) {
	var key, mime, kind string
	var size int64
	err := s.db.QueryRowContext(r.Context(), `SELECT storage_key,mime_type,artifact_type,byte_size FROM artifacts WHERE id=? AND user_id=? AND is_staged=0 AND deleted_at IS NULL`, r.PathValue("id"), user.ID).Scan(&key, &mime, &kind, &size)
	if errors.Is(err, sql.ErrNoRows) || s.assets == nil {
		writeError(w, 404, "Artifact not found")
		return
	}
	if err != nil {
		writeError(w, 500, "Could not load artifact")
		return
	}
	viewArchivedHTML := kind == "self_contained_html" && r.URL.Query().Get("view") == "1"
	if viewArchivedHTML && size > archivedHTMLPreviewLimit {
		writeError(w, http.StatusRequestEntityTooLarge, "This preserved page is too large to preview safely. Download it instead.")
		return
	}
	f, err := s.assets.Open(key)
	if err != nil {
		writeError(w, 404, "Artifact content missing")
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", mime)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	disposition := "attachment"
	if kind == "screenshot" || kind == "pdf" {
		disposition = "inline"
	}
	if viewArchivedHTML {
		raw, readErr := io.ReadAll(io.LimitReader(f, size+1))
		if readErr != nil || int64(len(raw)) != size {
			writeError(w, http.StatusInternalServerError, "Preserved page could not be opened safely")
			return
		}
		inert, transformErr := inertArchivedHTML(raw)
		if transformErr != nil {
			writeError(w, http.StatusInternalServerError, "Preserved page could not be opened safely")
			return
		}
		w.Header().Del("X-Frame-Options")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", "sandbox; default-src 'none'; img-src data: blob:; style-src 'unsafe-inline' data:; font-src data:; frame-ancestors 'self'")
		w.Header().Set("Content-Disposition", `inline; filename="self_contained_html"`)
		w.Header().Set("Content-Length", fmt.Sprint(len(inert)))
		_, _ = w.Write(inert)
		return
	}
	w.Header().Set("Content-Disposition", disposition+`; filename="`+kind+`"`)
	w.Header().Set("Content-Length", fmt.Sprint(size))
	_, _ = io.Copy(w, f)
}

func inertArchivedHTML(raw []byte) ([]byte, error) {
	document, err := html.Parse(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	var scrub func(*html.Node)
	scrub = func(parent *html.Node) {
		for node := parent.FirstChild; node != nil; {
			next := node.NextSibling
			if node.Type == html.ElementNode && archiveViewerDropTag(strings.ToLower(node.Data)) {
				parent.RemoveChild(node)
				node = next
				continue
			}
			if node.Type == html.ElementNode {
				attrs := node.Attr[:0]
				hasInert := false
				for _, attr := range node.Attr {
					name := strings.ToLower(attr.Key)
					if archiveViewerNavigationAttr(name) || strings.HasPrefix(name, "on") {
						continue
					}
					hasInert = hasInert || name == "inert"
					attrs = append(attrs, attr)
				}
				if strings.EqualFold(node.Data, "body") && !hasInert {
					attrs = append(attrs, html.Attribute{Key: "inert"})
				}
				node.Attr = attrs
			}
			scrub(node)
			node = next
		}
	}
	scrub(document)
	var out bytes.Buffer
	if err := html.Render(&out, document); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func archiveViewerDropTag(tag string) bool {
	switch tag {
	case "base", "embed", "frame", "iframe", "link", "meta", "object", "portal", "script", "noscript":
		return true
	default:
		return false
	}
}

func archiveViewerNavigationAttr(name string) bool {
	switch name {
	case "action", "formaction", "href", "ping", "srcdoc", "target":
		return true
	default:
		return false
	}
}
