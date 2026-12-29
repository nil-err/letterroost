package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/nil-err/letterroost/internal/archive"
	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/mimeparse"
)

// ---------- Navigation Tree ----------

type navFolderDTO struct {
	ID         string `json:"id"`
	Path       string `json:"path"`
	Name       string `json:"name"`
	ParentPath string `json:"parent_path"`
	Kind       string `json:"kind"`
	Count      int    `json:"count"`
}

type navAccountMonthDTO struct {
	Year  string `json:"year"`
	Month string `json:"month"`
	YM    string `json:"ym"`
	Count int    `json:"count"`
}

type navAccountDTO struct {
	ID           string               `json:"id"`
	Name         string               `json:"name"`
	Email        string               `json:"email"`
	ProviderType string               `json:"provider_type"`
	Sensitivity  string               `json:"sensitivity"`
	SyncStatus   string               `json:"sync_status"`
	LastSyncAt   *time.Time           `json:"last_sync_at,omitempty"`
	LastError    string               `json:"last_error"`
	InboxCount   int                  `json:"inbox_count"`
	UnreadCount  int                  `json:"unread_count"`
	SentCount    int                  `json:"sent_count"`
	TotalCount   int                  `json:"total_count"`
	Months       []navAccountMonthDTO `json:"months"`
}

func (s *Server) handleNavTree(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	agg, err := db.GetNavMessageAggregates(ctx, s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load navigation counts")
		return
	}
	folders, err := db.ListFoldersWithCounts(ctx, s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load folders")
		return
	}
	accounts, err := db.ListAccounts(ctx, s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load accounts")
		return
	}
	unified := agg.Unified
	acctCounts := agg.AccountCounts
	monthCounts := agg.MonthCounts

	monthsByAccount := make(map[string][]navAccountMonthDTO)
	for _, mc := range monthCounts {
		parts := strings.Split(mc.YearMonth, "-")
		if len(parts) != 2 {
			continue
		}
		monthsByAccount[mc.AccountID] = append(monthsByAccount[mc.AccountID], navAccountMonthDTO{
			Year:  parts[0],
			Month: parts[1],
			YM:    mc.YearMonth,
			Count: mc.Count,
		})
	}

	folderDTOs := make([]navFolderDTO, 0, len(folders))
	for _, fl := range folders {
		folderDTOs = append(folderDTOs, navFolderDTO{
			ID:         fl.ID,
			Path:       fl.Path,
			Name:       path.Base(fl.Path),
			ParentPath: fl.ParentPath,
			Kind:       fl.Kind,
			Count:      fl.MessageCount,
		})
	}

	acctDTOs := make([]navAccountDTO, 0, len(accounts))
	for _, acc := range accounts {
		dto := navAccountDTO{
			ID:           acc.ID,
			Name:         acc.Name,
			Email:        acc.Email,
			ProviderType: acc.ProviderType,
			Sensitivity:  acc.Sensitivity,
			SyncStatus:   acc.SyncStatus,
			LastSyncAt:   acc.LastSyncAt,
			LastError:    acc.LastError,
			Months:       monthsByAccount[acc.ID],
		}
		if dto.Months == nil {
			dto.Months = []navAccountMonthDTO{}
		}
		if c, ok := acctCounts[acc.ID]; ok {
			dto.InboxCount = c.InboxCount
			dto.UnreadCount = c.UnreadCount
			dto.SentCount = c.SentCount
			dto.TotalCount = c.TotalCount
		}
		acctDTOs = append(acctDTOs, dto)
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"unified":  unified,
		"folders":  folderDTOs,
		"accounts": acctDTOs,
	})
}

// ---------- Messages ----------

type folderRefDTO struct {
	ID   string `json:"id"`
	Path string `json:"path"`
	Kind string `json:"kind"`
}

type messageSummaryDTO struct {
	ID                 string              `json:"id"`
	AccountID          string              `json:"account_id"`
	AccountName        string              `json:"account_name"`
	AccountProvider    string              `json:"account_provider"`
	AccountSensitivity string              `json:"account_sensitivity"`
	ThreadID           string              `json:"thread_id"`
	FromText           string              `json:"from_text"`
	From               []mimeparse.Address `json:"from"`
	ToText             string              `json:"to_text"`
	Subject            string              `json:"subject"`
	Snippet            string              `json:"snippet"`
	DateUTC            time.Time           `json:"date_utc"`
	IsSent             bool                `json:"is_sent"`
	IsRead             bool                `json:"is_read"`
	IsStarred          bool                `json:"is_starred"`
	State              string              `json:"state"`
	InboxActive        bool                `json:"inbox_active"`
	HasAttachments     bool                `json:"has_attachments"`
	AttachmentCount    int                 `json:"attachment_count"`
	Folders            []folderRefDTO      `json:"folders"`
	RemoteRemoveError  string              `json:"remote_remove_error,omitempty"`
}

type attachmentDTO struct {
	ID          string `json:"id"`
	PartID      string `json:"part_id"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int64  `json:"size"`
	ContentID   string `json:"content_id,omitempty"`
	IsInline    bool   `json:"is_inline"`
}

type threadItemDTO struct {
	ID        string    `json:"id"`
	FromText  string    `json:"from_text"`
	Subject   string    `json:"subject"`
	Snippet   string    `json:"snippet"`
	DateUTC   time.Time `json:"date_utc"`
	IsSent    bool      `json:"is_sent"`
	IsRead    bool      `json:"is_read"`
	IsCurrent bool      `json:"is_current"`
}

type messageDetailDTO struct {
	ID                 string              `json:"id"`
	AccountID          string              `json:"account_id"`
	AccountName        string              `json:"account_name"`
	AccountEmail       string              `json:"account_email"`
	AccountProvider    string              `json:"account_provider"`
	AccountSensitivity string              `json:"account_sensitivity"`
	RemoteRemoveMode   string              `json:"remote_remove_mode"`
	MessageIDHeader    string              `json:"message_id_header"`
	ThreadID           string              `json:"thread_id"`
	DeliveredTo        string              `json:"delivered_to"`
	FromText           string              `json:"from_text"`
	From               []mimeparse.Address `json:"from"`
	ToText             string              `json:"to_text"`
	To                 []mimeparse.Address `json:"to"`
	CC                 []mimeparse.Address `json:"cc"`
	Subject            string              `json:"subject"`
	Snippet            string              `json:"snippet"`
	TextBody           string              `json:"text_body"`
	SanitizedHTML      string              `json:"sanitized_html"`
	DateUTC            time.Time           `json:"date_utc"`
	ReceivedAt         time.Time           `json:"received_at"`
	IsSent             bool                `json:"is_sent"`
	IsRead             bool                `json:"is_read"`
	IsStarred          bool                `json:"is_starred"`
	State              string              `json:"state"`
	InboxActive        bool                `json:"inbox_active"`
	ArchiveRelPath     string              `json:"archive_rel_path"`
	RawSize            int64               `json:"raw_size"`
	ParseWarning       string              `json:"parse_warning,omitempty"`
	RemoteRemovedAt    *time.Time          `json:"remote_removed_at,omitempty"`
	RemoteRemoveError  string              `json:"remote_remove_error,omitempty"`
	Attachments        []attachmentDTO     `json:"attachments"`
	Folders            []folderRefDTO      `json:"folders"`
	Thread             []threadItemDTO     `json:"thread"`
}

func parseAddressesJSON(raw string) []mimeparse.Address {
	if raw == "" {
		return []mimeparse.Address{}
	}
	var out []mimeparse.Address
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []mimeparse.Address{}
	}
	return out
}

func (s *Server) handleListMessages(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := r.URL.Query()

	limit := 50
	if lstr := strings.TrimSpace(q.Get("limit")); lstr != "" {
		if v, err := strconv.Atoi(lstr); err == nil && v > 0 {
			limit = v
		}
	}
	if limit > 200 {
		limit = 200
	}
	offset := 0
	if ostr := strings.TrimSpace(q.Get("offset")); ostr != "" {
		if v, err := strconv.Atoi(ostr); err == nil && v >= 0 {
			offset = v
		}
	}

	filter := db.SearchFilter{
		UnreadOnly:  q.Get("unread_only") == "1" || strings.EqualFold(q.Get("unread_only"), "true"),
		AccountID:   strings.TrimSpace(q.Get("account_id")),
		AccountName: strings.TrimSpace(q.Get("account")),
		From:        strings.TrimSpace(q.Get("from")),
		To:          strings.TrimSpace(q.Get("to")),
		FolderPath:  strings.TrimSpace(q.Get("folder")),
		State:       strings.ToUpper(strings.TrimSpace(q.Get("state"))),
		Month:       strings.TrimSpace(q.Get("month")),
		Limit:       limit,
		Offset:      offset,
	}
	if strings.EqualFold(q.Get("has_attachment"), "true") || q.Get("has_attachment") == "1" {
		filter.HasAttachment = true
	}
	if t, ok := parseQueryDate(q.Get("after")); ok {
		filter.After = &t
	}
	if t, ok := parseQueryDate(q.Get("before")); ok {
		filter.Before = &t
	}

	switch strings.ToLower(strings.TrimSpace(q.Get("view"))) {
	case "inbox":
		filter.InboxOnly = true
		filter.ExcludeLegacyTemp = true
	case "starred":
		filter.StarredOnly = true
	case "sent":
		filter.SentOnly = true
	case "legacy_temp":
		filter.LegacyTempOnly = true
	case "all", "":
		// Show all matching messages (when browsing an account month, exclude legacy temp).
		if filter.Month != "" && !filter.LegacyTempOnly {
			filter.ExcludeLegacyTemp = true
		}
	}

	if rawQ := strings.TrimSpace(q.Get("q")); rawQ != "" {
		filter = ParseSearchQuery(rawQ, filter)
	}

	total, err := db.CountSearchMessages(ctx, s.store.DB(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to count messages")
		return
	}
	msgs, err := db.SearchMessages(ctx, s.store.DB(), filter)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to search messages")
		return
	}

	accounts, err := db.ListAccounts(ctx, s.store.DB())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load accounts")
		return
	}
	acctMap := make(map[string]*db.Account, len(accounts))
	for _, a := range accounts {
		acctMap[a.ID] = a
	}

	msgIDs := make([]string, len(msgs))
	for i, m := range msgs {
		msgIDs[i] = m.ID
	}
	attCounts, _ := db.CountAttachmentsByMessageIDs(ctx, s.store.DB(), msgIDs)
	folderMap, _ := db.ListFoldersByMessageIDs(ctx, s.store.DB(), msgIDs)

	items := make([]messageSummaryDTO, 0, len(msgs))
	for _, m := range msgs {
		accName, accProv, accSens := "", "", ""
		if a, ok := acctMap[m.AccountID]; ok {
			accName = a.Name
			accProv = a.ProviderType
			accSens = a.Sensitivity
		}
		flRefs := make([]folderRefDTO, 0, len(folderMap[m.ID]))
		for _, fl := range folderMap[m.ID] {
			flRefs = append(flRefs, folderRefDTO{ID: fl.ID, Path: fl.Path, Kind: fl.Kind})
		}
		attCnt := attCounts[m.ID]
		items = append(items, messageSummaryDTO{
			ID:                 m.ID,
			AccountID:          m.AccountID,
			AccountName:        accName,
			AccountProvider:    accProv,
			AccountSensitivity: accSens,
			ThreadID:           m.ThreadID,
			FromText:           m.FromText,
			From:               parseAddressesJSON(m.FromJSON),
			ToText:             m.ToText,
			Subject:            m.Subject,
			Snippet:            m.Snippet,
			DateUTC:            m.DateUTC,
			IsSent:             m.IsSent,
			IsRead:             m.IsRead,
			IsStarred:          m.IsStarred,
			State:              m.State,
			InboxActive:        m.InboxActive,
			HasAttachments:     attCnt > 0,
			AttachmentCount:    attCnt,
			Folders:            flRefs,
			RemoteRemoveError:  m.RemoteRemoveError,
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"items":  items,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

func (s *Server) handleGetMessage(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	msg, err := db.GetMessageByID(ctx, s.store.DB(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "message not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load message")
		return
	}

	acc, _ := db.GetAccountByID(ctx, s.store.DB(), msg.AccountID)
	atts, err := db.ListAttachmentsByMessage(ctx, s.store.DB(), msg.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load attachments")
		return
	}
	folders, err := db.ListFoldersForMessage(ctx, s.store.DB(), msg.ID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "failed to load message folders")
		return
	}
	threadMsgs, _ := db.ListMessagesByThread(ctx, s.store.DB(), msg.ThreadID)

	attDTOs := make([]attachmentDTO, 0, len(atts))
	for _, a := range atts {
		attDTOs = append(attDTOs, attachmentDTO{
			ID:          a.ID,
			PartID:      a.PartID,
			Filename:    a.Filename,
			ContentType: a.ContentType,
			Size:        a.Size,
			ContentID:   a.ContentID,
			IsInline:    a.IsInline,
		})
	}
	flDTOs := make([]folderRefDTO, 0, len(folders))
	for _, fl := range folders {
		flDTOs = append(flDTOs, folderRefDTO{ID: fl.ID, Path: fl.Path, Kind: fl.Kind})
	}
	thrDTOs := make([]threadItemDTO, 0, len(threadMsgs))
	for _, tm := range threadMsgs {
		thrDTOs = append(thrDTOs, threadItemDTO{
			ID:        tm.ID,
			FromText:  tm.FromText,
			Subject:   tm.Subject,
			Snippet:   tm.Snippet,
			DateUTC:   tm.DateUTC,
			IsSent:    tm.IsSent,
			IsRead:    tm.IsRead,
			IsCurrent: tm.ID == msg.ID,
		})
	}

	rawHTML, parseWarning := s.loadMessageHTML(msg)
	sanitizedHTML := RewriteInlineCIDImages(SanitizeEmailHTML(rawHTML), msg.ID, atts)
	textBody := msg.TextBody
	if (msg.TextBodyDerived || strings.TrimSpace(textBody) == "") && strings.TrimSpace(rawHTML) != "" {
		if fullText := mimeparse.HTMLToPlainText(rawHTML); strings.TrimSpace(fullText) != "" {
			textBody = fullText
		}
	}

	detail := messageDetailDTO{
		ID:                msg.ID,
		AccountID:         msg.AccountID,
		MessageIDHeader:   msg.MessageIDHeader,
		ThreadID:          msg.ThreadID,
		DeliveredTo:       msg.DeliveredTo,
		FromText:          msg.FromText,
		From:              parseAddressesJSON(msg.FromJSON),
		ToText:            msg.ToText,
		To:                parseAddressesJSON(msg.ToJSON),
		CC:                parseAddressesJSON(msg.CCJSON),
		Subject:           msg.Subject,
		Snippet:           msg.Snippet,
		TextBody:          textBody,
		SanitizedHTML:     sanitizedHTML,
		DateUTC:           msg.DateUTC,
		ReceivedAt:        msg.ReceivedAt,
		IsSent:            msg.IsSent,
		IsRead:            msg.IsRead,
		IsStarred:         msg.IsStarred,
		State:             msg.State,
		InboxActive:       msg.InboxActive,
		ArchiveRelPath:    msg.ArchiveRelPath,
		RawSize:           msg.RawSize,
		ParseWarning:      parseWarning,
		RemoteRemovedAt:   msg.RemoteRemovedAt,
		RemoteRemoveError: msg.RemoteRemoveError,
		Attachments:       attDTOs,
		Folders:           flDTOs,
		Thread:            thrDTOs,
	}
	if acc != nil {
		detail.AccountName = acc.Name
		detail.AccountEmail = acc.Email
		detail.AccountProvider = acc.ProviderType
		detail.AccountSensitivity = acc.Sensitivity
		detail.RemoteRemoveMode = acc.RemoteRemoveMode
	}

	writeJSON(w, http.StatusOK, map[string]any{"message": detail})
}

// MIME parsing tolerates malformed parts. Keep underlying I/O failures out of the HTML cache.
type archiveReader struct {
	io.Reader
	err error
}

func (r *archiveReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if err != nil && err != io.EOF {
		r.err = err
	}
	return n, err
}

func (s *Server) loadMessageHTML(msg *db.Message) (string, string) {
	cacheKey := mimeparse.ArchiveCacheKey(msg.ArchiveRelPath, msg.ContentSHA256)
	htmlStr, err := s.htmlCache.GetOrLoad(cacheKey, func() (string, error) {
		if s.storage == nil || strings.TrimSpace(msg.ArchiveRelPath) == "" {
			return "", errors.New("missing archive")
		}
		f, err := s.storage.OpenArchive(msg.ArchiveRelPath)
		if err != nil {
			return "", err
		}
		defer f.Close()
		r := &archiveReader{Reader: f}
		html := mimeparse.ParseHTMLBody(r)
		return html, r.err
	})
	if err == nil {
		return htmlStr, msg.ParseWarning
	}
	s.logger.Warn("message archive unreadable", "message_id", msg.ID, "error_type", fmt.Sprintf("%T", err))
	warning := "无法读取邮件原件，正文可能仅包含截断的索引文本。"
	if msg.ParseWarning != "" {
		warning = msg.ParseWarning + "; " + warning
	}
	return msg.HTMLBody, warning
}

func matchesIfNoneMatch(headerVal, etag string) bool {
	if strings.TrimSpace(headerVal) == "" || etag == "" {
		return false
	}
	for _, candidate := range strings.Split(headerVal, ",") {
		c := strings.TrimSpace(candidate)
		if c == "*" || c == etag || strings.TrimPrefix(c, "W/") == etag {
			return true
		}
	}
	return false
}

func attachmentETag(msgSHA256, attID, partID string) string {
	h := sha256.Sum256([]byte(msgSHA256 + ":" + attID + ":" + partID))
	return `"` + hex.EncodeToString(h[:16]) + `"`
}

func (s *Server) handleGetMessageRaw(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	msg, err := db.GetMessageByID(r.Context(), s.store.DB(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "message not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load message")
		return
	}

	etag := ""
	if strings.TrimSpace(msg.ContentSHA256) != "" {
		etag = `"` + strings.TrimSpace(msg.ContentSHA256) + `"`
		if matchesIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
			w.Header().Set("ETag", etag)
			w.Header().Set("Cache-Control", "private, no-cache")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}

	f, err := s.storage.OpenArchive(msg.ArchiveRelPath)
	if err != nil {
		writeError(w, http.StatusNotFound, "archive eml file not found")
		return
	}
	defer f.Close()

	filename := path.Base(msg.ArchiveRelPath)
	if filename == "" || filename == "." || filename == "/" {
		filename = msg.ID + ".eml"
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Content-Type", "message/rfc822")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": sanitizeHeaderFilename(filename)}))
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = io.Copy(w, f)
}

func (s *Server) handleGetAttachment(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	msgID := r.PathValue("id")
	attID := r.PathValue("attId")

	msg, err := db.GetMessageByID(ctx, s.store.DB(), msgID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "message not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load message")
		return
	}
	att, err := db.GetAttachmentByID(ctx, s.store.DB(), msgID, attID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "attachment not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load attachment")
		return
	}

	etag := attachmentETag(msg.ContentSHA256, att.ID, att.PartID)
	if matchesIfNoneMatch(r.Header.Get("If-None-Match"), etag) {
		w.Header().Set("ETag", etag)
		w.Header().Set("Cache-Control", "private, no-cache")
		w.WriteHeader(http.StatusNotModified)
		return
	}

	f, err := s.storage.OpenArchive(msg.ArchiveRelPath)
	if err != nil {
		writeError(w, http.StatusNotFound, "archive eml file not found")
		return
	}
	defer f.Close()

	ct := strings.ToLower(strings.TrimSpace(att.ContentType))
	if ct == "" {
		ct = "application/octet-stream"
	}
	disposition := "attachment"
	if r.URL.Query().Get("inline") == "1" && isSafeInlineImageType(ct) {
		disposition = "inline"
	}
	filename := sanitizeHeaderFilename(att.Filename)
	if filename == "" {
		filename = fmt.Sprintf("attachment-%s.bin", att.ID)
	}

	// Stream on-demand directly from .eml MIME part into HTTP response.
	// private, no-cache ensures every request revalidates auth while honoring ETag -> 304.
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, no-cache")
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": filename}))
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")

	s.streamAttachment(w, f, att.PartID, msgID, attID)
}

func (s *Server) streamAttachment(w http.ResponseWriter, f io.Reader, partID, msgID, attID string) {
	// Extract directly; if part is missing before bytes are written, return 404.
	if _, err := mimeparse.ExtractPart(f, partID, &statusHeaderWriter{w: w}); err != nil {
		if errors.Is(err, mimeparse.ErrPartNotFound) {
			writeError(w, http.StatusNotFound, "attachment mime part not found in archive")
			return
		}
		s.logger.Warn("attachment extraction failed", "message_id", msgID, "att_id", attID, "error_type", fmt.Sprintf("%T", err))
	}
}

type statusHeaderWriter struct {
	w           http.ResponseWriter
	wroteHeader bool
}

func (sw *statusHeaderWriter) Write(p []byte) (int, error) {
	if !sw.wroteHeader {
		sw.wroteHeader = true
		sw.w.WriteHeader(http.StatusOK)
	}
	return sw.w.Write(p)
}

func isSafeInlineImageType(ct string) bool {
	switch ct {
	case "image/png", "image/jpeg", "image/jpg", "image/gif", "image/webp":
		return true
	default:
		return false
	}
}

func sanitizeHeaderFilename(raw string) string {
	raw = strings.TrimSpace(raw)
	raw = strings.ReplaceAll(raw, "\r", "")
	raw = strings.ReplaceAll(raw, "\n", "")
	raw = strings.ReplaceAll(raw, "/", "_")
	raw = strings.ReplaceAll(raw, `\`, "_")
	return raw
}

type archiveMessageRequest struct {
	CopyToFolderPath string `json:"copy_to_folder_path"`
	Note             string `json:"note"`
}

func (s *Server) handleArchiveMessage(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req archiveMessageRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}

	updated, err := s.archive.RequestArchive(r.Context(), archive.ArchiveRequest{
		MessageID:    id,
		CopyToFolder: strings.TrimSpace(req.CopyToFolderPath),
		Note:         strings.TrimSpace(req.Note),
	})
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "message not found")
			return
		}
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if s.syncMgr != nil {
		s.syncMgr.TriggerRemoteRemoval()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":           updated.ID,
		"state":        updated.State,
		"inbox_active": updated.InboxActive,
	})
}

type batchArchiveRequest struct {
	MessageIDs       []string `json:"message_ids"`
	CopyToFolderPath string   `json:"copy_to_folder_path"`
	Note             string   `json:"note"`
}

func (s *Server) handleBatchArchive(w http.ResponseWriter, r *http.Request) {
	var req batchArchiveRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	if len(req.MessageIDs) == 0 {
		writeError(w, http.StatusBadRequest, "message_ids must not be empty")
		return
	}

	type failedEntry struct {
		ID    string `json:"id"`
		Error string `json:"error"`
	}
	archived := make([]string, 0, len(req.MessageIDs))
	failed := make([]failedEntry, 0)

	for _, id := range req.MessageIDs {
		_, err := s.archive.RequestArchive(r.Context(), archive.ArchiveRequest{
			MessageID:    id,
			CopyToFolder: strings.TrimSpace(req.CopyToFolderPath),
			Note:         strings.TrimSpace(req.Note),
		})
		if err != nil {
			failed = append(failed, failedEntry{ID: id, Error: err.Error()})
			continue
		}
		archived = append(archived, id)
	}
	if len(archived) > 0 && s.syncMgr != nil {
		s.syncMgr.TriggerRemoteRemoval()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"archived": archived,
		"failed":   failed,
	})
}

type updateFlagsRequest struct {
	IsRead    *bool `json:"is_read"`
	IsStarred *bool `json:"is_starred"`
}

func (s *Server) handleUpdateMessageFlags(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	id := r.PathValue("id")
	msg, err := db.GetMessageByID(ctx, s.store.DB(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			writeError(w, http.StatusNotFound, "message not found")
			return
		}
		writeError(w, http.StatusInternalServerError, "failed to load message")
		return
	}

	var req updateFlagsRequest
	if err := decodeJSONBody(r, &req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid json body")
		return
	}
	isRead := msg.IsRead
	isStarred := msg.IsStarred
	if req.IsRead != nil {
		isRead = *req.IsRead
	}
	if req.IsStarred != nil {
		isStarred = *req.IsStarred
	}
	if err := db.UpdateMessageFlags(ctx, s.store.DB(), id, isRead, isStarred); err != nil {
		writeError(w, http.StatusInternalServerError, "failed to update flags")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":         id,
		"is_read":    isRead,
		"is_starred": isStarred,
	})
}
