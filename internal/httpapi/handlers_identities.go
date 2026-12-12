package httpapi

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/smtpsend"
)

type identityDTO struct {
	ID          string    `json:"id"`
	AccountID   string    `json:"account_id"`
	Email       string    `json:"email"`
	DisplayName string    `json:"display_name"`
	ReplyTo     string    `json:"reply_to"`
	Signature   string    `json:"signature"`
	IsDefault   bool      `json:"is_default"`
	CreatedAt   time.Time `json:"created_at"`
}

func toIdentityDTO(idn *db.AccountIdentity) identityDTO {
	return identityDTO{
		ID:          idn.ID,
		AccountID:   idn.AccountID,
		Email:       idn.Email,
		DisplayName: idn.DisplayName,
		ReplyTo:     idn.ReplyTo,
		Signature:   idn.Signature,
		IsDefault:   idn.IsDefault,
		CreatedAt:   idn.CreatedAt,
	}
}

type identityUpsertRequest struct {
	ID          string `json:"id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name"`
	ReplyTo     string `json:"reply_to"`
	Signature   string `json:"signature"`
	IsDefault   *bool  `json:"is_default"`
}

func (s *Server) handleListAccountIdentities(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	accountID := r.PathValue("id")
	if _, err := db.GetAccountByID(ctx, s.store.DB(), accountID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load account")
		return
	}

	idns, err := db.ListIdentitiesByAccount(ctx, s.store.DB(), accountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list account identities")
		return
	}
	out := make([]identityDTO, 0, len(idns))
	for _, idn := range idns {
		out = append(out, toIdentityDTO(idn))
	}
	writeJSON(w, http.StatusOK, map[string]any{"identities": out})
}

func (s *Server) handleCreateAccountIdentity(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	accountID := r.PathValue("id")
	if _, err := db.GetAccountByID(ctx, s.store.DB(), accountID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load account")
		return
	}

	var req identityUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	cleanEmail, cleanName, cleanReplyTo, err := smtpsend.ValidateIdentityInput(req.Email, req.DisplayName, req.ReplyTo)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	idn := &db.AccountIdentity{
		AccountID:   accountID,
		Email:       cleanEmail,
		DisplayName: cleanName,
		ReplyTo:     cleanReplyTo,
		Signature:   req.Signature,
		IsDefault:   req.IsDefault != nil && *req.IsDefault,
	}
	if err := db.CreateIdentityAtomic(ctx, s.store, idn); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			writeError(w, http.StatusConflict, "identity with this email already exists on this account")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to create identity")
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"identity": toIdentityDTO(idn)})
}

func (s *Server) handleUpdateAccountIdentity(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	accountID := r.PathValue("id")
	if _, err := db.GetAccountByID(ctx, s.store.DB(), accountID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load account")
		return
	}

	var req identityUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	identityID := strings.TrimSpace(r.PathValue("identityId"))
	if identityID == "" {
		identityID = strings.TrimSpace(req.ID)
	}
	if identityID == "" {
		identityID = strings.TrimSpace(r.URL.Query().Get("identity_id"))
	}
	if identityID == "" {
		writeError(w, http.StatusBadRequest, "identity id is required")
		return
	}

	existing, err := db.GetIdentityByID(ctx, s.store.DB(), accountID, identityID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "identity not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load identity")
		return
	}

	nextEmail := existing.Email
	if strings.TrimSpace(req.Email) != "" {
		nextEmail = req.Email
	}
	cleanEmail, cleanName, cleanReplyTo, err := smtpsend.ValidateIdentityInput(nextEmail, req.DisplayName, req.ReplyTo)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	existing.Email = cleanEmail
	existing.DisplayName = cleanName
	existing.ReplyTo = cleanReplyTo
	existing.Signature = req.Signature
	if req.IsDefault != nil {
		existing.IsDefault = *req.IsDefault
	}

	if err := db.UpdateIdentityAtomic(ctx, s.store, existing); err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			writeError(w, http.StatusConflict, "identity with this email already exists on this account")
			return
		}
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "identity not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to update identity")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"identity": toIdentityDTO(existing)})
}

func (s *Server) handleDeleteAccountIdentity(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	accountID := r.PathValue("id")
	if _, err := db.GetAccountByID(ctx, s.store.DB(), accountID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load account")
		return
	}

	identityID := strings.TrimSpace(r.PathValue("identityId"))
	if identityID == "" {
		identityID = strings.TrimSpace(r.URL.Query().Get("identity_id"))
	}
	if identityID == "" {
		var body struct {
			ID string `json:"id"`
		}
		if err := decodeJSONBody(r, &body); err == nil {
			identityID = strings.TrimSpace(body.ID)
		}
	}
	if identityID == "" {
		writeError(w, http.StatusBadRequest, "identity id is required")
		return
	}

	if err := db.DeleteIdentityForAccount(ctx, s.store.DB(), accountID, identityID); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "identity not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete identity")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": identityID})
}
