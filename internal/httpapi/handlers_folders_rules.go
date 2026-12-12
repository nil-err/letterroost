package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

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
	for _, item := range itemsBefore {
		folderNow, ferr := db.GetFolderByID(ctx, s.store.DB(), item.FolderID)
		msg, merr := db.GetMessageByID(ctx, s.store.DB(), item.MessageID)
		if ferr != nil || merr != nil {
			continue
		}
		acc, aerr := db.GetAccountByID(ctx, s.store.DB(), msg.AccountID)
		accName := ""
		if aerr == nil && acc != nil {
			accName = acc.Name
		}
		linkName := storage.CollectionLinkFilename(accName, msg.ID, msg.ArchiveRelPath)
		newRel, lerr := s.storage.EnsureCollectionLink(msg.ArchiveRelPath, folderNow.Path, linkName)
		if lerr == nil {
			oldRel := item.CollectionRelPath
			item.CollectionRelPath = newRel
			_ = db.UpsertFolderItem(ctx, s.store.DB(), item)
			if oldRel != "" && oldRel != newRel {
				_ = s.storage.RemoveCollectionLink(oldRel)
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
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
