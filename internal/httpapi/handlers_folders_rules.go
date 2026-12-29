package httpapi

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
)

// ---------- Processing Folders ----------

type folderPathRequest struct {
	Path string `json:"path"`
}

func (s *Server) handleCreateFolder(w http.ResponseWriter, r *http.Request) {
	var req folderPathRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	folder, err := db.EnsureFolder(r.Context(), s.store.DB(), req.Path, db.FolderKindCollection)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"folder": navFolderDTO{
			ID:         folder.ID,
			Path:       folder.Path,
			Name:       lastPathSegment(folder.Path),
			ParentPath: folder.ParentPath,
			Kind:       folder.Kind,
		},
	})
}

func (s *Server) handleRenameFolder(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	cur, err := db.GetFolderByID(ctx, s.store.DB(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "folder not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load folder")
		return
	}
	if cur.Kind == db.FolderKindSystem {
		writeError(w, http.StatusBadRequest, "system folders cannot be renamed")
		return
	}

	var req folderPathRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	itemsBefore, err := db.ListFolderItemsByFolderPrefix(ctx, s.store.DB(), cur.Path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list folder items")
		return
	}

	updated, err := db.RenameFolder(ctx, s.store, id, req.Path)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	// Re-link physical collections/ hard links to match renamed folder path (never touching archive/ originals).
	failures := 0
	for _, item := range itemsBefore {
		failed := func(stage string, err error) {
			failures++
			s.logger.Warn("folder rename collection link failed", "folder_id", item.FolderID, "message_id", item.MessageID, "stage", stage, "error_type", fmt.Sprintf("%T", err))
		}
		folderNow, ferr := db.GetFolderByID(ctx, s.store.DB(), item.FolderID)
		msg, merr := db.GetMessageByID(ctx, s.store.DB(), item.MessageID)
		if ferr != nil || merr != nil {
			failed("lookup", errors.Join(ferr, merr))
			continue
		}
		acc, aerr := db.GetAccountByID(ctx, s.store.DB(), msg.AccountID)
		accName := ""
		if aerr == nil && acc != nil {
			accName = acc.Name
		}
		linkName := storage.CollectionLinkFilename(accName, msg.ID, msg.ArchiveRelPath)
		newRel, lerr := s.storage.EnsureCollectionLink(msg.ArchiveRelPath, folderNow.Path, linkName)
		if lerr != nil {
			failed("link", lerr)
			continue
		}
		oldRel := item.CollectionRelPath
		item.CollectionRelPath = newRel
		if err := db.UpsertFolderItem(ctx, s.store.DB(), item); err != nil {
			failed("update", err)
			continue
		}
		if oldRel != "" && oldRel != newRel {
			if err := s.storage.RemoveCollectionLink(oldRel); err != nil {
				failed("cleanup", err)
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"relink_failures": failures,
		"folder": navFolderDTO{
			ID:         updated.ID,
			Path:       updated.Path,
			Name:       lastPathSegment(updated.Path),
			ParentPath: updated.ParentPath,
			Kind:       updated.Kind,
		},
	})
}

func (s *Server) handleDeleteFolder(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	folder, err := db.GetFolderByID(ctx, s.store.DB(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "folder not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load folder")
		return
	}
	if folder.Kind == db.FolderKindSystem {
		writeError(w, http.StatusBadRequest, "system folders cannot be deleted")
		return
	}

	// Capture physical collection links first, then remove DB subtree, then remove ONLY collections/ links.
	items, err := db.ListFolderItemsByFolderPrefix(ctx, s.store.DB(), folder.Path)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list folder items")
		return
	}
	if err := db.DeleteFolderSubtree(ctx, s.store.DB(), folder.Path); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to delete folder")
		return
	}
	for _, item := range items {
		if item.CollectionRelPath != "" {
			_ = s.storage.RemoveCollectionLink(item.CollectionRelPath)
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id, "path": folder.Path})
}

type copyToFolderRequest struct {
	FolderPath string `json:"folder_path"`
	Note       string `json:"note"`
}

func (s *Server) handleCopyMessageToFolder(w http.ResponseWriter, r *http.Request) {
	msgID := r.PathValue("id")
	var req copyToFolderRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.FolderPath) == "" {
		writeError(w, http.StatusBadRequest, "folder_path is required")
		return
	}
	item, err := s.archive.CopyToFolder(r.Context(), msgID, req.FolderPath, strings.TrimSpace(req.Note))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "message not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	folder, _ := db.GetFolderByID(r.Context(), s.store.DB(), item.FolderID)
	writeJSON(w, http.StatusOK, map[string]any{
		"folder_id":           item.FolderID,
		"folder_path":         folderPathOrEmpty(folder),
		"message_id":          item.MessageID,
		"collection_rel_path": item.CollectionRelPath,
		"copied_at":           item.CopiedAt,
	})
}

func (s *Server) handleRemoveMessageFromFolder(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	msgID := r.PathValue("id")
	folderID := r.PathValue("folderId")

	folder, err := db.GetFolderByID(ctx, s.store.DB(), folderID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "folder not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load folder")
		return
	}
	if err := s.archive.RemoveFromFolder(ctx, msgID, folder.Path); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "message is not in folder")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to remove message from folder")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"removed":    true,
		"message_id": msgID,
		"folder_id":  folderID,
	})
}

// ---------- Triage Rules ----------

type ruleDTO struct {
	ID                   string    `json:"id"`
	Name                 string    `json:"name"`
	Enabled              bool      `json:"enabled"`
	Priority             int       `json:"priority"`
	AccountID            string    `json:"account_id"`
	MatchFrom            string    `json:"match_from"`
	MatchTo              string    `json:"match_to"`
	MatchSubject         string    `json:"match_subject"`
	ActionCopyFolderPath string    `json:"action_copy_folder_path"`
	ActionAutoArchive    bool      `json:"action_auto_archive"`
	CreatedAt            time.Time `json:"created_at"`
}

func toRuleDTO(r *db.TriageRule) ruleDTO {
	return ruleDTO{
		ID:                   r.ID,
		Name:                 r.Name,
		Enabled:              r.Enabled,
		Priority:             r.Priority,
		AccountID:            r.AccountID,
		MatchFrom:            r.MatchFrom,
		MatchTo:              r.MatchTo,
		MatchSubject:         r.MatchSubject,
		ActionCopyFolderPath: r.ActionCopyFolderPath,
		ActionAutoArchive:    r.ActionAutoArchive,
		CreatedAt:            r.CreatedAt,
	}
}

type ruleUpsertRequest struct {
	Name                 string `json:"name"`
	Enabled              *bool  `json:"enabled"`
	Priority             *int   `json:"priority"`
	AccountID            string `json:"account_id"`
	MatchFrom            string `json:"match_from"`
	MatchTo              string `json:"match_to"`
	MatchSubject         string `json:"match_subject"`
	ActionCopyFolderPath string `json:"action_copy_folder_path"`
	ActionAutoArchive    bool   `json:"action_auto_archive"`
}

func (s *Server) handleListRules(w http.ResponseWriter, r *http.Request) {
	rules, err := db.ListTriageRules(r.Context(), s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list triage rules")
		return
	}
	out := make([]ruleDTO, 0, len(rules))
	for _, rule := range rules {
		out = append(out, toRuleDTO(rule))
	}
	writeJSON(w, http.StatusOK, map[string]any{"rules": out})
}

func (s *Server) handleCreateRule(w http.ResponseWriter, r *http.Request) {
	var req ruleUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "rule name is required")
		return
	}
	if strings.TrimSpace(req.MatchFrom) == "" && strings.TrimSpace(req.MatchTo) == "" && strings.TrimSpace(req.MatchSubject) == "" {
		writeError(w, http.StatusBadRequest, "at least one match condition (match_from, match_to, match_subject) is required")
		return
	}
	copyPath := strings.TrimSpace(req.ActionCopyFolderPath)
	if copyPath != "" {
		var err error
		copyPath, err = db.CleanFolderPath(copyPath)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	enabled := true
	if req.Enabled != nil {
		enabled = *req.Enabled
	}
	priority := 100
	if req.Priority != nil {
		priority = *req.Priority
	}

	rule := &db.TriageRule{
		Name:                 strings.TrimSpace(req.Name),
		Enabled:              enabled,
		Priority:             priority,
		AccountID:            strings.TrimSpace(req.AccountID),
		MatchFrom:            strings.TrimSpace(req.MatchFrom),
		MatchTo:              strings.TrimSpace(req.MatchTo),
		MatchSubject:         strings.TrimSpace(req.MatchSubject),
		ActionCopyFolderPath: copyPath,
		ActionAutoArchive:    req.ActionAutoArchive,
	}
	if err := db.CreateTriageRule(r.Context(), s.store.DB(), rule); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create triage rule")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"rule": toRuleDTO(rule)})
}

func (s *Server) handleUpdateRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	existing, err := db.GetTriageRuleByID(ctx, s.store.DB(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "triage rule not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load triage rule")
		return
	}

	var req ruleUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.Name) == "" {
		writeError(w, http.StatusBadRequest, "rule name is required")
		return
	}
	if strings.TrimSpace(req.MatchFrom) == "" && strings.TrimSpace(req.MatchTo) == "" && strings.TrimSpace(req.MatchSubject) == "" {
		writeError(w, http.StatusBadRequest, "at least one match condition is required")
		return
	}
	copyPath := strings.TrimSpace(req.ActionCopyFolderPath)
	if copyPath != "" {
		copyPath, err = db.CleanFolderPath(copyPath)
		if err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	existing.Name = strings.TrimSpace(req.Name)
	if req.Enabled != nil {
		existing.Enabled = *req.Enabled
	}
	if req.Priority != nil {
		existing.Priority = *req.Priority
	}
	existing.AccountID = strings.TrimSpace(req.AccountID)
	existing.MatchFrom = strings.TrimSpace(req.MatchFrom)
	existing.MatchTo = strings.TrimSpace(req.MatchTo)
	existing.MatchSubject = strings.TrimSpace(req.MatchSubject)
	existing.ActionCopyFolderPath = copyPath
	existing.ActionAutoArchive = req.ActionAutoArchive

	if err := db.UpdateTriageRule(ctx, s.store.DB(), existing); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update triage rule")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"rule": toRuleDTO(existing)})
}

func (s *Server) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := db.DeleteTriageRule(r.Context(), s.store.DB(), id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "triage rule not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete triage rule")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

type ruleDryRunRequest struct {
	RuleID       string `json:"rule_id"`
	AccountID    string `json:"account_id"`
	MatchFrom    string `json:"match_from"`
	MatchTo      string `json:"match_to"`
	MatchSubject string `json:"match_subject"`
	Days         int    `json:"days"`
	SampleLimit  int    `json:"sample_limit"`
}

type ruleDryRunSampleDTO struct {
	ID          string    `json:"id"`
	AccountID   string    `json:"account_id"`
	AccountName string    `json:"account_name,omitempty"`
	FromText    string    `json:"from_text"`
	Subject     string    `json:"subject"`
	DateUTC     time.Time `json:"date_utc"`
}

// handleDryRunRule previews historical matches for an existing rule (path {id} or rule_id)
// or inline unsaved rule match fields over the past N days (read-only).
func (s *Server) handleDryRunRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req ruleDryRunRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json body")
			return
		}
	}

	ruleID := strings.TrimSpace(r.PathValue("id"))
	if ruleID == "" {
		ruleID = strings.TrimSpace(req.RuleID)
	}

	var rule *db.TriageRule
	if ruleID != "" {
		var err error
		rule, err = db.GetTriageRuleByID(ctx, s.store.DB(), ruleID)
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "triage rule not found")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to load triage rule")
			return
		}
	} else {
		rule = &db.TriageRule{
			AccountID:    strings.TrimSpace(req.AccountID),
			MatchFrom:    strings.TrimSpace(req.MatchFrom),
			MatchTo:      strings.TrimSpace(req.MatchTo),
			MatchSubject: strings.TrimSpace(req.MatchSubject),
		}
	}

	if strings.TrimSpace(rule.MatchFrom) == "" && strings.TrimSpace(rule.MatchTo) == "" && strings.TrimSpace(rule.MatchSubject) == "" {
		writeError(w, http.StatusBadRequest, "at least one match condition is required")
		return
	}

	days := req.Days
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	sampleLimit := req.SampleLimit
	if sampleLimit <= 0 {
		sampleLimit = 10
	}
	if sampleLimit > 50 {
		sampleLimit = 50
	}

	since := s.now().UTC().AddDate(0, 0, -days)
	msgs, err := db.ListRecentMessagesWindow(ctx, s.store.DB(), rule.AccountID, since, 5000)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to scan messages for dry-run")
		return
	}

	accounts, _ := db.ListAccounts(ctx, s.store.DB())
	accNames := make(map[string]string, len(accounts))
	for _, a := range accounts {
		accNames[a.ID] = a.Name
	}

	matchedCount := 0
	samples := make([]ruleDryRunSampleDTO, 0, sampleLimit)
	for _, m := range msgs {
		if !archive.MatchesTriageRuleMessage(rule, m) {
			continue
		}
		matchedCount++
		if len(samples) < sampleLimit {
			samples = append(samples, ruleDryRunSampleDTO{
				ID:          m.ID,
				AccountID:   m.AccountID,
				AccountName: accNames[m.AccountID],
				FromText:    m.FromText,
				Subject:     m.Subject,
				DateUTC:     m.DateUTC,
			})
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"days":          days,
		"total_scanned": len(msgs),
		"matched_count": matchedCount,
		"samples":       samples,
	})
}

type ruleReplayRequest struct {
	Days             int   `json:"days"`
	Limit            int   `json:"limit"`
	ApplyAutoArchive bool  `json:"apply_auto_archive"`
	EmitWebhooks     *bool `json:"emit_webhooks"`
}

// handleReplayRule applies a saved triage rule to matching messages from the past N days
// (bounded window, idempotent folder linking, optional replay=true mail.collected webhooks).
func (s *Server) handleReplayRule(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ruleID := strings.TrimSpace(r.PathValue("id"))
	rule, err := db.GetTriageRuleByID(ctx, s.store.DB(), ruleID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "triage rule not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load triage rule")
		return
	}

	var req ruleReplayRequest
	if r.Body != nil && r.ContentLength != 0 {
		if err := decodeJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json body")
			return
		}
	}

	days := req.Days
	if days <= 0 {
		days = 30
	}
	if days > 365 {
		days = 365
	}
	limit := req.Limit
	if limit <= 0 {
		limit = 200
	}
	if limit > 500 {
		limit = 500
	}
	emitWebhooks := true
	if req.EmitWebhooks != nil {
		emitWebhooks = *req.EmitWebhooks
	}

	since := s.now().UTC().AddDate(0, 0, -days)
	msgs, err := db.ListRecentMessagesWindow(ctx, s.store.DB(), rule.AccountID, since, 5000)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to scan messages for rule replay")
		return
	}

	matched := 0
	copied := 0
	alreadyLinked := 0
	archived := 0
	webhooksEnqueued := 0
	skippedLimit := 0
	failed, applied := 0, 0

	for _, m := range msgs {
		if !archive.MatchesTriageRuleMessage(rule, m) {
			continue
		}
		matched++
		if matched > limit {
			skippedLimit++
			continue
		}
		if fp := strings.TrimSpace(rule.ActionCopyFolderPath); fp != "" {
			newlyCopied, enq, cerr := s.archive.ReplayCopyToFolder(ctx, m.ID, fp, "triage-replay:"+rule.Name, emitWebhooks)
			if cerr != nil {
				s.logger.Error("rule replay copy failed", "rule_id", rule.ID, "message_id", m.ID, "error", cerr)
				failed++
				continue
			}
			if newlyCopied {
				copied++
			} else {
				alreadyLinked++
			}
			webhooksEnqueued += enq
		}
		if req.ApplyAutoArchive && rule.ActionAutoArchive && m.InboxActive && m.State == db.StateArchivedLocal {
			if _, aerr := s.archive.RequestArchive(ctx, archive.ArchiveRequest{MessageID: m.ID}); aerr != nil {
				s.logger.Error("rule replay archive failed", "rule_id", rule.ID, "message_id", m.ID, "error", aerr)
				failed++
				continue
			}
			archived++
		}
		applied++
	}

	if archived > 0 && s.syncMgr != nil {
		s.syncMgr.TriggerRemoteRemoval()
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"rule_id":           rule.ID,
		"days":              days,
		"total_scanned":     len(msgs),
		"matched_count":     matched,
		"applied_count":     applied,
		"failed_count":      failed,
		"copied_count":      copied,
		"already_linked":    alreadyLinked,
		"archived_count":    archived,
		"webhooks_enqueued": webhooksEnqueued,
		"truncated_count":   skippedLimit,
	})
}

func lastPathSegment(p string) string {
	idx := strings.LastIndexByte(p, '/')
	if idx < 0 {
		return p
	}
	return p[idx+1:]
}

func folderPathOrEmpty(f *db.Folder) string {
	if f == nil {
		return ""
	}
	return f.Path
}
