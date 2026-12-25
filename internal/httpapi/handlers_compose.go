package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/mail"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
	"github.com/nil-err/letterroost/internal/smtpsend"
	"github.com/nil-err/letterroost/internal/storage"
)

// addressInputList accepts either [{"name":"...","address":"a@example.com"}] or ["a@example.com", "Name <a@example.com>"].
type addressInputList []mimeparse.Address

func (a *addressInputList) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*a = nil
		return nil
	}
	var rawItems []json.RawMessage
	if err := json.Unmarshal(data, &rawItems); err != nil {
		return err
	}
	out := make([]mimeparse.Address, 0, len(rawItems))
	for _, item := range rawItems {
		s := strings.TrimSpace(string(item))
		if strings.HasPrefix(s, `"`) {
			var str string
			if err := json.Unmarshal(item, &str); err != nil {
				return err
			}
			str = strings.TrimSpace(str)
			if str == "" {
				continue
			}
			if err := smtpsend.CheckNoCRLF("address", str); err != nil {
				return err
			}
			if parsed, err := mail.ParseAddress(str); err == nil && parsed != nil {
				out = append(out, mimeparse.Address{Name: strings.TrimSpace(parsed.Name), Address: strings.TrimSpace(parsed.Address)})
			} else {
				out = append(out, mimeparse.Address{Address: str})
			}
			continue
		}
		var obj mimeparse.Address
		if err := json.Unmarshal(item, &obj); err != nil {
			return err
		}
		if strings.TrimSpace(obj.Address) == "" {
			continue
		}
		out = append(out, mimeparse.Address{
			Name:    strings.TrimSpace(obj.Name),
			Address: strings.TrimSpace(obj.Address),
		})
	}
	*a = out
	return nil
}

// ---------- Compose Context (Smart Reply-From) ----------

type composeContextResponse struct {
	Mode                   string                           `json:"mode"`
	AccountID              string                           `json:"account_id"`
	AccountName            string                           `json:"account_name"`
	AccountEmail           string                           `json:"account_email"`
	AccountSensitivity     string                           `json:"account_sensitivity"`
	AllowCustomFrom        bool                             `json:"allow_custom_from"`
	AllowedFromDomains     []string                         `json:"allowed_from_domains"`
	SuggestedFrom          smtpsend.ReplyFromSuggestion     `json:"suggested_from"`
	Identities             []identityDTO                    `json:"identities"`
	To                     []mimeparse.Address              `json:"to"`
	CC                     []mimeparse.Address              `json:"cc"`
	Subject                string                           `json:"subject"`
	InReplyTo              string                           `json:"in_reply_to"`
	References             []string                         `json:"references"`
	TextBody               string                           `json:"text_body"`
	ReplyToMessageID       string                           `json:"reply_to_message_id"`
	ForwardSourceMessageID string                           `json:"forward_source_message_id"`
	ForwardAttachments     []smtpsend.ForwardAttachmentInfo `json:"forward_attachments"`
}

func (s *Server) handleComposeContext(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	msgID := r.PathValue("id")
	mode := strings.TrimSpace(r.URL.Query().Get("mode"))
	if r.Method == http.MethodPost {
		var body struct {
			Mode string `json:"mode"`
		}
		if err := decodeJSONBody(r, &body); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json body")
			return
		}
		if strings.TrimSpace(body.Mode) != "" {
			mode = strings.TrimSpace(body.Mode)
		}
	}

	cc, err := smtpsend.BuildComposeContextWithHTMLCache(ctx, s.store, s.storage, msgID, mode, s.htmlCache)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "message not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	idnDTOs := make([]identityDTO, 0, len(cc.Identities))
	for _, idn := range cc.Identities {
		idnDTOs = append(idnDTOs, toIdentityDTO(idn))
	}

	writeJSON(w, http.StatusOK, composeContextResponse{
		Mode:                   cc.Mode,
		AccountID:              cc.AccountID,
		AccountName:            cc.AccountName,
		AccountEmail:           cc.AccountEmail,
		AccountSensitivity:     cc.AccountSensitivity,
		AllowCustomFrom:        cc.AllowCustomFrom,
		AllowedFromDomains:     cc.AllowedFromDomains,
		SuggestedFrom:          cc.SuggestedFrom,
		Identities:             idnDTOs,
		To:                     cc.To,
		CC:                     cc.CC,
		Subject:                cc.Subject,
		InReplyTo:              cc.InReplyTo,
		References:             cc.References,
		TextBody:               cc.TextBody,
		ReplyToMessageID:       cc.ReplyToMessageID,
		ForwardSourceMessageID: cc.ForwardSourceMessageID,
		ForwardAttachments:     cc.ForwardAttachments,
	})
}

// ---------- Drafts CRUD & Attachments ----------

type draftAttachmentDTO struct {
	ID                 string    `json:"id"`
	DraftID            string    `json:"draft_id"`
	Filename           string    `json:"filename"`
	ContentType        string    `json:"content_type"`
	Size               int64     `json:"size"`
	IsForwarded        bool      `json:"is_forwarded"`
	SourceMessageID    string    `json:"source_message_id,omitempty"`
	SourceAttachmentID string    `json:"source_attachment_id,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
}

type draftDTO struct {
	ID                     string               `json:"id"`
	AccountID              string               `json:"account_id"`
	AccountName            string               `json:"account_name"`
	AccountEmail           string               `json:"account_email"`
	AccountSensitivity     string               `json:"account_sensitivity"`
	FromAddress            string               `json:"from_address"`
	FromName               string               `json:"from_name"`
	ReplyTo                string               `json:"reply_to"`
	Mode                   string               `json:"mode"`
	To                     []mimeparse.Address  `json:"to"`
	CC                     []mimeparse.Address  `json:"cc"`
	BCC                    []mimeparse.Address  `json:"bcc"`
	Subject                string               `json:"subject"`
	TextBody               string               `json:"text_body"`
	HTMLBody               string               `json:"html_body"`
	ReplyToMessageID       string               `json:"reply_to_message_id"`
	InReplyTo              string               `json:"in_reply_to"`
	References             []string             `json:"references"`
	ForwardSourceMessageID string               `json:"forward_source_message_id"`
	Attachments            []draftAttachmentDTO `json:"attachments"`
	ContentDigest          string               `json:"content_digest"`
	CreatedBy              string               `json:"created_by"`
	MCPApprovalActive      bool                 `json:"mcp_approval_active"`
	MCPApprovalExpiresAt   *time.Time           `json:"mcp_approval_expires_at,omitempty"`
	CreatedAt              time.Time            `json:"created_at"`
	UpdatedAt              time.Time            `json:"updated_at"`
}

func toDraftAttachmentDTO(a *db.DraftAttachment) draftAttachmentDTO {
	return draftAttachmentDTO{
		ID:                 a.ID,
		DraftID:            a.DraftID,
		Filename:           a.Filename,
		ContentType:        a.ContentType,
		Size:               a.Size,
		IsForwarded:        a.SourceMessageID != "" && a.SourceAttachmentID != "",
		SourceMessageID:    a.SourceMessageID,
		SourceAttachmentID: a.SourceAttachmentID,
		CreatedAt:          a.CreatedAt,
	}
}

func (s *Server) toDraftDTO(d *db.Draft, acc *db.Account, atts []*db.DraftAttachment) draftDTO {
	attDTOs := make([]draftAttachmentDTO, 0, len(atts))
	for _, a := range atts {
		attDTOs = append(attDTOs, toDraftAttachmentDTO(a))
	}
	var refs []string
	if d.ReferencesJSON != "" {
		_ = json.Unmarshal([]byte(d.ReferencesJSON), &refs)
	}
	if refs == nil {
		refs = []string{}
	}
	now := s.now().UTC()
	digest := db.ComputeDraftContentDigest(d, atts)
	approvalActive := strings.TrimSpace(d.ApprovalTokenHash) != "" &&
		d.ApprovalExpiresAt != nil &&
		now.Before(*d.ApprovalExpiresAt) &&
		subtle.ConstantTimeCompare([]byte(digest), []byte(d.ApprovalContentDigest)) == 1
	var approvalExp *time.Time
	if approvalActive {
		approvalExp = d.ApprovalExpiresAt
	}
	dto := draftDTO{
		ID:                     d.ID,
		AccountID:              d.AccountID,
		FromAddress:            d.FromAddress,
		FromName:               d.FromName,
		ReplyTo:                d.ReplyTo,
		Mode:                   d.Mode,
		To:                     parseAddressesJSON(d.ToJSON),
		CC:                     parseAddressesJSON(d.CCJSON),
		BCC:                    parseAddressesJSON(d.BCCJSON),
		Subject:                d.Subject,
		TextBody:               d.TextBody,
		HTMLBody:               d.HTMLBody,
		ReplyToMessageID:       d.ReplyToMessageID,
		InReplyTo:              d.InReplyTo,
		References:             refs,
		ForwardSourceMessageID: d.ForwardSourceMessageID,
		Attachments:            attDTOs,
		ContentDigest:          digest,
		CreatedBy:              d.CreatedBy,
		MCPApprovalActive:      approvalActive,
		MCPApprovalExpiresAt:   approvalExp,
		CreatedAt:              d.CreatedAt,
		UpdatedAt:              d.UpdatedAt,
	}
	if acc != nil {
		dto.AccountName = acc.Name
		dto.AccountEmail = acc.Email
		dto.AccountSensitivity = acc.Sensitivity
	}
	return dto
}

type draftUpsertRequest struct {
	AccountID              string           `json:"account_id"`
	FromAddress            string           `json:"from_address"`
	FromName               string           `json:"from_name"`
	ReplyTo                string           `json:"reply_to"`
	Mode                   string           `json:"mode"`
	To                     addressInputList `json:"to"`
	CC                     addressInputList `json:"cc"`
	BCC                    addressInputList `json:"bcc"`
	Subject                string           `json:"subject"`
	TextBody               string           `json:"text_body"`
	HTMLBody               string           `json:"html_body"`
	ReplyToMessageID       string           `json:"reply_to_message_id"`
	InReplyTo              string           `json:"in_reply_to"`
	References             []string         `json:"references"`
	ForwardSourceMessageID string           `json:"forward_source_message_id"`
	ForwardAttachmentIDs   []string         `json:"forward_attachment_ids"`
}

func validateDraftHeaderFields(req *draftUpsertRequest) error {
	for _, pair := range [][2]string{
		{"from_address", req.FromAddress},
		{"from_name", req.FromName},
		{"reply_to", req.ReplyTo},
		{"subject", req.Subject},
		{"in_reply_to", req.InReplyTo},
	} {
		if err := smtpsend.CheckNoCRLF(pair[0], pair[1]); err != nil {
			return err
		}
	}
	for _, r := range req.References {
		if err := smtpsend.CheckNoCRLF("references", r); err != nil {
			return err
		}
	}
	for _, group := range []struct {
		name  string
		addrs []mimeparse.Address
	}{
		{"to", req.To},
		{"cc", req.CC},
		{"bcc", req.BCC},
	} {
		for _, a := range group.addrs {
			if err := smtpsend.CheckNoCRLF(group.name+".name", a.Name); err != nil {
				return err
			}
			if err := smtpsend.CheckNoCRLF(group.name+".address", a.Address); err != nil {
				return err
			}
		}
	}
	return nil
}

func normalizeDraftMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case db.DraftModeReply:
		return db.DraftModeReply
	case db.DraftModeReplyAll:
		return db.DraftModeReplyAll
	case db.DraftModeForward:
		return db.DraftModeForward
	default:
		return db.DraftModeCompose
	}
}

func (s *Server) handleListDrafts(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	accountID := strings.TrimSpace(r.URL.Query().Get("account_id"))
	drafts, err := db.ListDrafts(ctx, s.store.DB(), accountID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to list drafts")
		return
	}
	accounts, err := db.ListAccounts(ctx, s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load accounts")
		return
	}
	accMap := make(map[string]*db.Account, len(accounts))
	for _, a := range accounts {
		accMap[a.ID] = a
	}

	draftIDs := make([]string, len(drafts))
	for i, d := range drafts {
		draftIDs[i] = d.ID
	}
	attMap, err := db.ListDraftAttachmentsByDraftIDs(ctx, s.store.DB(), draftIDs)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load draft attachments")
		return
	}

	out := make([]draftDTO, 0, len(drafts))
	for _, d := range drafts {
		out = append(out, s.toDraftDTO(d, accMap[d.AccountID], attMap[d.ID]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"drafts": out})
}

func (s *Server) handleGetDraft(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	d, err := db.GetDraftByID(ctx, s.store.DB(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "draft not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load draft")
		return
	}
	acc, _ := db.GetAccountByID(ctx, s.store.DB(), d.AccountID)
	atts, err := db.ListDraftAttachments(ctx, s.store.DB(), d.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load draft attachments")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"draft": s.toDraftDTO(d, acc, atts)})
}

func (s *Server) handleCreateDraft(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	var req draftUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if strings.TrimSpace(req.AccountID) == "" {
		writeError(w, http.StatusBadRequest, "account_id is required")
		return
	}
	if err := validateDraftHeaderFields(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	acc, err := db.GetAccountByID(ctx, s.store.DB(), strings.TrimSpace(req.AccountID))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "account not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load account")
		return
	}

	d := &db.Draft{
		AccountID:              acc.ID,
		FromAddress:            strings.TrimSpace(req.FromAddress),
		FromName:               strings.TrimSpace(req.FromName),
		ReplyTo:                strings.TrimSpace(req.ReplyTo),
		Mode:                   normalizeDraftMode(req.Mode),
		ToJSON:                 mimeparse.FormatAddressesJSON(req.To),
		CCJSON:                 mimeparse.FormatAddressesJSON(req.CC),
		BCCJSON:                mimeparse.FormatAddressesJSON(req.BCC),
		Subject:                req.Subject,
		TextBody:               req.TextBody,
		HTMLBody:               req.HTMLBody,
		ReplyToMessageID:       strings.TrimSpace(req.ReplyToMessageID),
		InReplyTo:              strings.TrimSpace(req.InReplyTo),
		ReferencesJSON:         mimeparse.FormatStringsJSON(req.References),
		ForwardSourceMessageID: strings.TrimSpace(req.ForwardSourceMessageID),
		CreatedBy:              "web",
	}

	// Resolve requested forwarded attachments before persisting so bad IDs fail cleanly.
	var fwdAtts []*db.DraftAttachment
	if d.ForwardSourceMessageID != "" && len(req.ForwardAttachmentIDs) > 0 {
		seen := make(map[string]struct{}, len(req.ForwardAttachmentIDs))
		for _, attID := range req.ForwardAttachmentIDs {
			attID = strings.TrimSpace(attID)
			if attID == "" {
				continue
			}
			if _, dup := seen[attID]; dup {
				continue
			}
			seen[attID] = struct{}{}
			srcAtt, aerr := db.GetAttachmentByID(ctx, s.store.DB(), d.ForwardSourceMessageID, attID)
			if aerr != nil {
				if errors.Is(aerr, db.ErrNotFound) {
					writeError(w, http.StatusBadRequest, fmt.Sprintf("forward attachment %q not found on source message", attID))
					return
				}
				writeError(w, http.StatusInternalServerError, "failed to validate forward attachment")
				return
			}
			fname := strings.TrimSpace(srcAtt.Filename)
			if fname == "" {
				fname = fmt.Sprintf("attachment-%s.bin", srcAtt.ID)
			}
			fwdAtts = append(fwdAtts, &db.DraftAttachment{
				Filename:           fname,
				ContentType:        srcAtt.ContentType,
				Size:               srcAtt.Size,
				SourceMessageID:    d.ForwardSourceMessageID,
				SourceAttachmentID: srcAtt.ID,
			})
		}
	}

	err = s.store.WithTx(ctx, func(tx *sql.Tx) error {
		if err := db.CreateDraft(ctx, tx, d); err != nil {
			return err
		}
		for _, fa := range fwdAtts {
			fa.DraftID = d.ID
			if err := db.InsertDraftAttachment(ctx, tx, fa); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to create draft")
		return
	}

	writeJSON(w, http.StatusCreated, map[string]any{"draft": s.toDraftDTO(d, acc, fwdAtts)})
}

var errDraftContentChanged = errors.New("draft changed; reopen and review it before making changes")

func readDraftForMutation(ctx context.Context, tx *sql.Tx, id, ifMatch string) (*db.Draft, []*db.DraftAttachment, error) {
	draft, err := db.GetDraftByID(ctx, tx, id)
	if err != nil {
		return nil, nil, err
	}
	atts, err := db.ListDraftAttachments(ctx, tx, id)
	if err != nil {
		return nil, nil, err
	}
	if ifMatch != "" && ifMatch != fmt.Sprintf("%q", db.ComputeDraftContentDigest(draft, atts)) {
		return nil, nil, errDraftContentChanged
	}
	return draft, atts, nil
}

func (s *Server) mutateDraftAttachments(ctx context.Context, id, ifMatch string, mutate func(*sql.Tx) error) (string, error) {
	var digest string
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		draft, _, err := readDraftForMutation(ctx, tx, id, ifMatch)
		if err != nil {
			return err
		}
		if err := mutate(tx); err != nil {
			return err
		}
		atts, err := db.ListDraftAttachments(ctx, tx, id)
		if err != nil {
			return err
		}
		digest = db.ComputeDraftContentDigest(draft, atts)
		return nil
	})
	return digest, err
}

func writeDraftMutationError(w http.ResponseWriter, err error, fallback string) {
	switch {
	case errors.Is(err, errDraftContentChanged):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, db.ErrNotFound):
		writeError(w, http.StatusNotFound, "draft, attachment, or account not found")
	default:
		writeError(w, http.StatusInternalServerError, fallback)
	}
}

func (s *Server) handleUpdateDraft(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	var req draftUpsertRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if err := validateDraftHeaderFields(&req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	var acc *db.Account
	var existing *db.Draft
	var atts []*db.DraftAttachment
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		var err error
		existing, atts, err = readDraftForMutation(ctx, tx, id, r.Header.Get("If-Match"))
		if err != nil {
			return err
		}
		nextAccountID := existing.AccountID
		if strings.TrimSpace(req.AccountID) != "" {
			nextAccountID = strings.TrimSpace(req.AccountID)
		}
		acc, err = db.GetAccountByID(ctx, tx, nextAccountID)
		if err != nil {
			return err
		}

		existing.AccountID = acc.ID
		existing.FromAddress = strings.TrimSpace(req.FromAddress)
		existing.FromName = strings.TrimSpace(req.FromName)
		existing.ReplyTo = strings.TrimSpace(req.ReplyTo)
		if strings.TrimSpace(req.Mode) != "" {
			existing.Mode = normalizeDraftMode(req.Mode)
		}
		existing.ToJSON = mimeparse.FormatAddressesJSON(req.To)
		existing.CCJSON = mimeparse.FormatAddressesJSON(req.CC)
		existing.BCCJSON = mimeparse.FormatAddressesJSON(req.BCC)
		existing.Subject = req.Subject
		existing.TextBody = req.TextBody
		existing.HTMLBody = req.HTMLBody
		if req.ReplyToMessageID != "" {
			existing.ReplyToMessageID = strings.TrimSpace(req.ReplyToMessageID)
		}
		if req.InReplyTo != "" {
			existing.InReplyTo = strings.TrimSpace(req.InReplyTo)
		}
		if req.References != nil {
			existing.ReferencesJSON = mimeparse.FormatStringsJSON(req.References)
		}
		if req.ForwardSourceMessageID != "" {
			existing.ForwardSourceMessageID = strings.TrimSpace(req.ForwardSourceMessageID)
		}

		return db.UpdateDraft(ctx, tx, existing)
	})
	if err != nil {
		writeDraftMutationError(w, err, "failed to update draft")
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{"draft": s.toDraftDTO(existing, acc, atts)})
}

func (s *Server) handleDeleteDraft(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	if err := db.DeleteDraft(ctx, s.store.DB(), id); err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "draft not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to delete draft")
		return
	}
	_ = s.storage.RemoveDraftDir(id)
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": id})
}

func (s *Server) handleUploadDraftAttachment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	draftID := r.PathValue("id")
	ifMatch := r.Header.Get("If-Match")
	if ifMatch == "" {
		writeError(w, http.StatusPreconditionRequired, "If-Match with the reviewed draft digest is required")
		return
	}

	ctHeader := strings.TrimSpace(r.Header.Get("Content-Type"))
	mediaType, _, _ := mime.ParseMediaType(ctHeader)

	// Optional JSON mode to attach an existing archived message's attachment when forwarding.
	if strings.EqualFold(mediaType, "application/json") {
		var req struct {
			SourceMessageID    string `json:"source_message_id"`
			SourceAttachmentID string `json:"source_attachment_id"`
		}
		if err := decodeJSONBody(r, &req); err != nil {
			writeError(w, http.StatusBadRequest, "invalid json body")
			return
		}
		srcAtt, err := db.GetAttachmentByID(ctx, s.store.DB(), strings.TrimSpace(req.SourceMessageID), strings.TrimSpace(req.SourceAttachmentID))
		if err != nil {
			if errors.Is(err, db.ErrNotFound) {
				writeError(w, http.StatusNotFound, "source attachment not found")
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to load source attachment")
			return
		}
		fname := strings.TrimSpace(srcAtt.Filename)
		if fname == "" {
			fname = fmt.Sprintf("attachment-%s.bin", srcAtt.ID)
		}
		da := &db.DraftAttachment{
			DraftID:            draftID,
			Filename:           fname,
			ContentType:        srcAtt.ContentType,
			Size:               srcAtt.Size,
			SourceMessageID:    srcAtt.MessageID,
			SourceAttachmentID: srcAtt.ID,
		}
		digest, err := s.mutateDraftAttachments(ctx, draftID, ifMatch, func(tx *sql.Tx) error {
			return db.InsertDraftAttachment(ctx, tx, da)
		})
		if err != nil {
			writeDraftMutationError(w, err, "failed to link forward attachment")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"attachment":     toDraftAttachmentDTO(da),
			"content_digest": digest,
		})
		return
	}

	maxBytes := s.maxDraftAttachmentBytes
	if maxBytes <= 0 {
		maxBytes = storage.DefaultMaxDraftAttachmentBytes
	}
	// Cap raw multipart request body slightly above maxBytes for multipart framing overhead.
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes+(1<<20))

	mr, err := r.MultipartReader()
	if err != nil {
		writeError(w, http.StatusBadRequest, "expected multipart/form-data with 'file' field")
		return
	}
	for {
		part, perr := mr.NextPart()
		if perr != nil {
			var maxErr *http.MaxBytesError
			if errors.As(perr, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("attachment exceeds maximum size (%d bytes)", maxBytes))
				return
			}
			writeError(w, http.StatusBadRequest, "missing 'file' multipart field")
			return
		}
		if part.FormName() != "file" {
			_ = part.Close()
			continue
		}

		filename := strings.TrimSpace(part.FileName())
		if filename == "" {
			filename = "attachment.bin"
		}
		if err := smtpsend.CheckNoCRLF("filename", filename); err != nil {
			_ = part.Close()
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		partCT := strings.TrimSpace(part.Header.Get("Content-Type"))
		if partCT == "" {
			partCT = "application/octet-stream"
		}
		if err := smtpsend.CheckNoCRLF("content_type", partCT); err != nil {
			_ = part.Close()
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}

		attID := "datt_" + uuid.NewString()
		hasher := sha256.New()
		relPath, size, werr := s.storage.WriteDraftAttachment(draftID, attID, filename, io.TeeReader(part, hasher), maxBytes)
		_ = part.Close()
		if werr != nil {
			var maxErr *http.MaxBytesError
			if errors.Is(werr, storage.ErrAttachmentTooLarge) || errors.As(werr, &maxErr) {
				writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("attachment exceeds maximum size (%d bytes)", maxBytes))
				return
			}
			if errors.Is(werr, storage.ErrInvalidPath) {
				writeError(w, http.StatusBadRequest, werr.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "failed to store draft attachment")
			return
		}

		da := &db.DraftAttachment{
			ID:             attID,
			DraftID:        draftID,
			Filename:       filename,
			ContentType:    partCT,
			Size:           size,
			StorageRelPath: relPath,
			ContentSHA256:  hex.EncodeToString(hasher.Sum(nil)),
		}
		digest, err := s.mutateDraftAttachments(ctx, draftID, ifMatch, func(tx *sql.Tx) error {
			return db.InsertDraftAttachment(ctx, tx, da)
		})
		if err != nil {
			_ = s.storage.RemoveDraftAttachment(relPath)
			writeDraftMutationError(w, err, "failed to persist draft attachment metadata")
			return
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"attachment":     toDraftAttachmentDTO(da),
			"content_digest": digest,
		})
		return
	}
}

func (s *Server) handleDeleteDraftAttachment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	draftID := r.PathValue("id")
	attID := r.PathValue("attId")

	ifMatch := r.Header.Get("If-Match")
	if ifMatch == "" {
		writeError(w, http.StatusPreconditionRequired, "If-Match with the reviewed draft digest is required")
		return
	}
	var att *db.DraftAttachment
	digest, err := s.mutateDraftAttachments(ctx, draftID, ifMatch, func(tx *sql.Tx) error {
		var err error
		att, err = db.GetDraftAttachmentByID(ctx, tx, draftID, attID)
		if err != nil {
			return err
		}
		return db.DeleteDraftAttachment(ctx, tx, draftID, attID)
	})
	if err != nil {
		writeDraftMutationError(w, err, "failed to delete draft attachment")
		return
	}

	// Only remove temporary uploaded file under drafts/; NEVER touch archive/ originals for forwarded refs.
	if strings.TrimSpace(att.StorageRelPath) != "" {
		_ = s.storage.RemoveDraftAttachment(att.StorageRelPath)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"deleted":        true,
		"id":             attID,
		"content_digest": digest,
	})
}

// ---------- Send Draft & Direct Send ----------

type sendDraftRequest struct {
	IdempotencyKey        string `json:"idempotency_key"`
	ExpectedContentDigest string `json:"expected_content_digest"`
}

type sendDirectRequest struct {
	AccountID              string           `json:"account_id"`
	FromAddress            string           `json:"from_address"`
	FromName               string           `json:"from_name"`
	ReplyTo                string           `json:"reply_to"`
	To                     addressInputList `json:"to"`
	CC                     addressInputList `json:"cc"`
	BCC                    addressInputList `json:"bcc"`
	Subject                string           `json:"subject"`
	TextBody               string           `json:"text_body"`
	HTMLBody               string           `json:"html_body"`
	InReplyTo              string           `json:"in_reply_to"`
	References             []string         `json:"references"`
	ForwardSourceMessageID string           `json:"forward_source_message_id"`
	ForwardAttachmentIDs   []string         `json:"forward_attachment_ids"`
	IdempotencyKey         string           `json:"idempotency_key"`
}

func (s *Server) handleSendDraft(w http.ResponseWriter, r *http.Request) {
	if s.sender == nil {
		writeError(w, http.StatusServiceUnavailable, "smtp send service is not configured")
		return
	}
	draftID := r.PathValue("id")
	var req sendDraftRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if idemKey == "" {
		idemKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}

	res, err := s.sender.SendReviewedDraft(r.Context(), draftID, idemKey, req.ExpectedContentDigest)
	if err != nil {
		s.writeSendError(w, err)
		return
	}
	s.writeSendSuccess(w, r, res)
}

func (s *Server) handleSendDirect(w http.ResponseWriter, r *http.Request) {
	if s.sender == nil {
		writeError(w, http.StatusServiceUnavailable, "smtp send service is not configured")
		return
	}
	var req sendDirectRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	idemKey := strings.TrimSpace(req.IdempotencyKey)
	if idemKey == "" {
		idemKey = strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	}

	var fwdRefs []smtpsend.ForwardAttachmentRef
	if strings.TrimSpace(req.ForwardSourceMessageID) != "" {
		for _, attID := range req.ForwardAttachmentIDs {
			if strings.TrimSpace(attID) != "" {
				fwdRefs = append(fwdRefs, smtpsend.ForwardAttachmentRef{
					MessageID:    strings.TrimSpace(req.ForwardSourceMessageID),
					AttachmentID: strings.TrimSpace(attID),
				})
			}
		}
	}

	res, err := s.sender.SendDirect(r.Context(), smtpsend.SendRequest{
		AccountID:          strings.TrimSpace(req.AccountID),
		FromAddress:        strings.TrimSpace(req.FromAddress),
		FromName:           strings.TrimSpace(req.FromName),
		ReplyTo:            strings.TrimSpace(req.ReplyTo),
		To:                 req.To,
		Cc:                 req.CC,
		Bcc:                req.BCC,
		Subject:            req.Subject,
		TextBody:           req.TextBody,
		HTMLBody:           req.HTMLBody,
		InReplyTo:          strings.TrimSpace(req.InReplyTo),
		References:         req.References,
		ForwardAttachments: fwdRefs,
		IdempotencyKey:     idemKey,
	})
	if err != nil {
		s.writeSendError(w, err)
		return
	}
	s.writeSendSuccess(w, r, res)
}

func (s *Server) writeSendError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, smtpsend.ErrDraftContentChanged),
		errors.Is(err, smtpsend.ErrSendInProgress),
		errors.Is(err, smtpsend.ErrSMTPDeliveryAmbiguous):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, smtpsend.ErrSentArchivePending):
		writeError(w, http.StatusInternalServerError, err.Error())
	case errors.Is(err, smtpsend.ErrHeaderInjection),
		errors.Is(err, smtpsend.ErrInvalidEmail),
		errors.Is(err, smtpsend.ErrInvalidFromAddress),
		errors.Is(err, smtpsend.ErrCustomFromNotAllowed),
		errors.Is(err, smtpsend.ErrDomainNotAllowed),
		errors.Is(err, smtpsend.ErrNoRecipients),
		errors.Is(err, smtpsend.ErrAccountDisabled),
		errors.Is(err, smtpsend.ErrSMTPNotConfigured):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, smtpsend.ErrSMTPDeliveryFailed):
		writeError(w, http.StatusBadGateway, err.Error())
	default:
		writeError(w, http.StatusInternalServerError, err.Error())
	}
}

func (s *Server) writeSendSuccess(w http.ResponseWriter, r *http.Request, res *smtpsend.SendResult) {
	msg := res.Message
	acc, _ := db.GetAccountByID(r.Context(), s.store.DB(), msg.AccountID)
	attCnt := 0
	if atts, err := db.ListAttachmentsByMessage(r.Context(), s.store.DB(), msg.ID); err == nil {
		attCnt = len(atts)
	}
	summary := messageSummaryDTO{
		ID:              msg.ID,
		AccountID:       msg.AccountID,
		ThreadID:        msg.ThreadID,
		FromText:        msg.FromText,
		From:            parseAddressesJSON(msg.FromJSON),
		ToText:          msg.ToText,
		Subject:         msg.Subject,
		Snippet:         msg.Snippet,
		DateUTC:         msg.DateUTC,
		IsSent:          msg.IsSent,
		IsRead:          msg.IsRead,
		IsStarred:       msg.IsStarred,
		State:           msg.State,
		InboxActive:     msg.InboxActive,
		HasAttachments:  attCnt > 0,
		AttachmentCount: attCnt,
		Folders:         []folderRefDTO{},
	}
	if acc != nil {
		summary.AccountName = acc.Name
		summary.AccountProvider = acc.ProviderType
		summary.AccountSensitivity = acc.Sensitivity
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sent":              true,
		"deduplicated":      res.Deduplicated,
		"from_address":      res.FromAddress,
		"message_id_header": res.MessageIDHeader,
		"message":           summary,
	})
}
